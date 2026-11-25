// This file implements NetManager's local container attachment API.
// oakestra-cni calls these endpoints over unix socket. NetManager
// configures the container network and announces it to the Oakestra overlay.

package handlers

import (
	"NetManager/env"
	"NetManager/logger"
	"NetManager/model"
	"NetManager/network"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gorilla/mux"
)

const maxAttachmentRequestBytes = 64 << 10

type containerAttachmentHandler struct {
	// attach configures the container namespace and returns its interfaces,
	// addresses, and routes.
	attach func(model.AttachRequest) (model.AttachResult, error)

	// detach removes the attachment by key.
	detach func(model.DetachRequest) error

	// announce publishes the service name, instance number, and IPv4 and IPv6
	// addresses. It returns an error if the broker does not acknowledge the
	// publish.
	announce func(serviceName string, instance int, ipv4, ipv6 string) error

	// refresh schedules a local service-table refresh after a successful
	// announcement.
	refresh func(model.ServiceRef)

	// Keep detach from racing an attach that has set up the network but has
	// not finished its deployment announcement yet.
	mu sync.Mutex
}

// RegisterContainerAttachmentRoutes registers the typed API after NetManager
// registration. The caller must only mount these routes on the Unix socket.
func RegisterContainerAttachmentRoutes(router *mux.Router, environment *env.Environment) {
	h := containerAttachmentHandler{
		attach: environment.Attach,
		detach: environment.Detach,
		announce: func(name string, instance int, ipv4, ipv6 string) error {
			return announceDeployment(name, instance, ipv4, ipv6, true)
		},
		refresh: func(service model.ServiceRef) {
			go updateInternalProxyDataStructures(environment, service.Name, service.InstanceNumber)
		},
	}
	h.register(router)
}

// register registers the CNI routes for attaching / detaching containers
func (h *containerAttachmentHandler) register(router *mux.Router) {
	router.HandleFunc("/container/attach", h.handleAttach).Methods(http.MethodPost)
	router.HandleFunc("/container/detach", h.handleDetach).Methods(http.MethodPost)
}

// handleAttach configures a container's network and returns the attachment
// details after the broker acknowledges the deployment announcement.
// The environment rolls back partial setup on attach failure. If setup
// succeeds but the announcement fails, the handler attempts to detach.
func (h *containerAttachmentHandler) handleAttach(w http.ResponseWriter, r *http.Request) {
	var request model.AttachRequest
	if err := decodeAttachmentRequest(w, r, &request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := checkAttachRequest(request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if r.Context().Err() != nil {
		return
	}

	// configure the container network and report duplicate keys as conflicts
	result, err := h.attach(request)
	if err != nil {
		if errors.Is(err, env.ErrAttachmentExists) {
			http.Error(w, err.Error(), http.StatusConflict)
		} else {
			writeAttachmentFailure(w, err)
		}
		return
	}

	// extract the bare IPv4 and IPv6 addresses for the MQTT announcement
	var ipv4, ipv6 string
	for _, assigned := range result.Addresses {
		addr := assigned.Address.Addr()
		if addr.Is4() {
			ipv4 = addr.String()
		} else if addr.Is6() {
			ipv6 = addr.String()
		}
	}
	// announce the deployment and attempt to detach if the announcement fails
	if err := h.announce(request.Service.Name, request.Service.InstanceNumber, ipv4, ipv6); err != nil {
		err = fmt.Errorf("announce deployment: %w", err)
		if rollbackErr := h.detach(model.DetachRequest{Key: request.Key}); rollbackErr != nil {
			err = errors.Join(err, fmt.Errorf("rollback: %w", rollbackErr))
		}
		writeAttachmentFailure(w, err)
		return
	}

	// schedule a local service-table refresh and return the attachment result
	h.refresh(request.Service)
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(result); err != nil {
		logger.ErrorLogger().Printf("Write container attachment result: %v", err)
	}
}

// handleDetach removes a container's network attachment by key idempotently,
// without requiring a live network namespace. It returns HTTP 204 if cleanup
// succeeds or the attachment is already absent.
func (h *containerAttachmentHandler) handleDetach(w http.ResponseWriter, r *http.Request) {
	var request model.DetachRequest
	if err := decodeAttachmentRequest(w, r, &request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := checkAttachmentKey(request.Key); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.detach(request); err != nil {
		writeAttachmentFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// decodeAttachmentRequest decodes exactly one JSON value from the request
// body into dst. It limits the body to 64 KiB and rejects unknown fields.
func decodeAttachmentRequest(w http.ResponseWriter, r *http.Request, request any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAttachmentRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(request); err != nil {
		return fmt.Errorf("decode attachment request: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("expected exactly one JSON value")
	}
	return nil
}

// checkAttachRequest validates the attachment key, service reference,
// absolute namespace path, and any requested port mappings.
func checkAttachRequest(request model.AttachRequest) error {
	if err := checkAttachmentKey(request.Key); err != nil {
		return err
	}
	if err := validateDeploymentName(request.Service.Name); err != nil {
		return err
	}
	if request.Service.InstanceNumber < 0 {
		return errors.New("container service instance number must not be negative")
	}
	if !filepath.IsAbs(request.NetNSPath) {
		return errors.New("container namespace path must be absolute")
	}
	for _, mapping := range request.PortMappings {
		if !network.ValidPortMapping(mapping) {
			return fmt.Errorf("invalid port mapping: %+v", mapping)
		}
	}
	return nil
}

func checkAttachmentKey(key model.AttachmentKey) error {
	if strings.TrimSpace(key.NetworkName) == "" || strings.TrimSpace(key.ContainerID) == "" || strings.TrimSpace(key.IfName) == "" {
		return errors.New("attachment key requires networkName, containerID, and ifName")
	}
	if key.NetworkName == model.LegacyAttachmentNetwork {
		return errors.New("network name is reserved for legacy attachments")
	}
	return nil
}

// writeAttachmentFailure logs the error and returns it to the caller as HTTP
// 500.
func writeAttachmentFailure(w http.ResponseWriter, err error) {
	logger.ErrorLogger().Printf("Container attachment API: %v", err)
	http.Error(w, err.Error(), http.StatusInternalServerError)
}
