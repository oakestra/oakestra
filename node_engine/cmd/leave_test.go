package cmd

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// A tool that calls `NodeEngine leave` goes by its exit code.
func TestLeave(t *testing.T) {
	// never the control API of a node that runs on the machine under test
	old := controlPort
	t.Cleanup(func() { controlPort = old })
	controlPort = 1 // nothing listens there

	t.Run("outside p2p mode", func(t *testing.T) {
		// without a config file the node is in cluster mode
		if err := leaveCmd.RunE(leaveCmd, nil); err == nil || !strings.Contains(err.Error(), "p2p mode") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("without an engine that answers", func(t *testing.T) {
		if _, err := leaveP2PNetwork(); err == nil {
			t.Error("reported as sent")
		}
	})
	t.Run("told", func(t *testing.T) {
		engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"told":2,"members":3}`))
		}))
		t.Cleanup(engine.Close)
		_, port, err := net.SplitHostPort(engine.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		controlPort, _ = strconv.Atoi(port)
		report, err := leaveP2PNetwork()
		if err != nil || report.Told != 2 || report.Members != 3 {
			t.Errorf("got %+v, %v", report, err)
		}
	})
}
