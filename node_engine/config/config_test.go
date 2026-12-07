package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func useTempConfig(t *testing.T) {
	t.Helper()

	originalDir, originalPath := confDir, confPath
	confDir = t.TempDir()
	confPath = filepath.Join(confDir, "conf.json")
	t.Cleanup(func() {
		confDir, confPath = originalDir, originalPath
	})
}

func TestConcurrentReadCreatesDefaultConfig(t *testing.T) {
	useTempConfig(t)

	const readers = 32
	start := make(chan struct{})
	errs := make(chan error, readers)
	var wg sync.WaitGroup

	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got, err := Read()
			if err != nil {
				errs <- err
				return
			}
			if !reflect.DeepEqual(got, Default()) {
				errs <- fmt.Errorf("Read() = %#v, want default configuration", got)
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	data, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("reading persisted config: %v", err)
	}
	var persisted ConfFile
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("persisted config is invalid JSON: %v", err)
	}
	if !reflect.DeepEqual(persisted, Default()) {
		t.Fatalf("persisted config = %#v, want default configuration", persisted)
	}
}

func TestConcurrentReadRepairsInvalidConfigOnce(t *testing.T) {
	useTempConfig(t)

	if err := os.WriteFile(confPath, []byte("not-json"), 0644); err != nil {
		t.Fatalf("writing invalid config: %v", err)
	}

	const readers = 32
	type result struct {
		conf ConfFile
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, readers)
	var wg sync.WaitGroup

	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			conf, err := Read()
			results <- result{conf: conf, err: err}
		}()
	}

	close(start)
	wg.Wait()
	close(results)

	repairErrors := 0
	for result := range results {
		if result.err != nil {
			repairErrors++
			continue
		}
		if !reflect.DeepEqual(result.conf, Default()) {
			t.Errorf("Read() = %#v after repair, want default configuration", result.conf)
		}
	}
	if repairErrors != 1 {
		t.Errorf("repair errors = %d, want exactly one", repairErrors)
	}
}

func TestConcurrentReadWrite(t *testing.T) {
	useTempConfig(t)

	if err := Write(Default()); err != nil {
		t.Fatalf("writing initial config: %v", err)
	}

	const (
		writers       = 8
		readers       = 16
		operations    = 100
		totalRoutines = writers + readers
	)
	start := make(chan struct{})
	errs := make(chan error, totalRoutines)
	var wg sync.WaitGroup

	for writer := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for operation := range operations {
				cfg := Default()
				cfg.ClusterAddress = fmt.Sprintf("writer-%d-operation-%d", writer, operation)
				if err := Write(cfg); err != nil {
					errs <- fmt.Errorf("Write(): %w", err)
					return
				}
			}
		}()
	}

	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range operations {
				cfg, err := Read()
				if err != nil {
					errs <- fmt.Errorf("Read(): %w", err)
					return
				}
				if cfg.ConfVersion != Default().ConfVersion {
					errs <- fmt.Errorf("Read() returned incomplete config: %#v", cfg)
					return
				}
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	data, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("reading final config: %v", err)
	}
	var persisted ConfFile
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("final config is invalid JSON: %v", err)
	}
}

func TestImageCredentialProvidersRoundTrip(t *testing.T) {
	useTempConfig(t)

	cfg := Default()
	cfg.ImageCredentialProviders = []ImageCredentialProvider{
		{
			Name:        "ocm",
			Path:        "/usr/local/bin/ocm-agent",
			Args:        []string{"image-credential", "--state-dir", "/etc/oakestra/credentials-manager"},
			APIVersion:  "credentialprovider.oakestra.io/v1",
			MatchImages: []string{"registry.example.com", "*.registry.example.com:5000/team"},
		},
		{
			Name:        "ecr",
			Path:        "/usr/local/bin/ecr-credential-provider",
			APIVersion:  "credentialprovider.kubelet.k8s.io/v1",
			MatchImages: []string{"*.dkr.ecr.*.amazonaws.com"},
		},
	}
	if err := Write(cfg); err != nil {
		t.Fatalf("Write(): %v", err)
	}
	got, err := Read()
	if err != nil {
		t.Fatalf("Read(): %v", err)
	}
	if !reflect.DeepEqual(got, cfg) {
		t.Fatalf("Read() = %#v, want %#v", got, cfg)
	}

	// The keys are the kubelet's CredentialProviderConfig names.
	data, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("reading persisted config: %v", err)
	}
	var raw struct {
		Providers []map[string]json.RawMessage `json:"image_credential_providers"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("persisted config is invalid JSON: %v", err)
	}
	if len(raw.Providers) != 2 {
		t.Fatalf("persisted %d providers, want 2", len(raw.Providers))
	}
	for _, key := range []string{"name", "path", "args", "apiVersion", "matchImages"} {
		if _, ok := raw.Providers[0][key]; !ok {
			t.Errorf("persisted provider has no %q key: %s", key, data)
		}
	}
}

func TestConfigWithoutImageCredentialProviders(t *testing.T) {
	useTempConfig(t)

	if err := os.WriteFile(confPath, []byte(`{"conf_version":"1.0","csi_drivers":null}`), 0644); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	got, err := Read()
	if err != nil {
		t.Fatalf("Read(): %v", err)
	}
	if got.ImageCredentialProviders != nil {
		t.Fatalf("ImageCredentialProviders = %#v, want nil", got.ImageCredentialProviders)
	}
}
