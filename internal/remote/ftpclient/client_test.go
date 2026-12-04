package ftpclient

import (
	"strings"
	"testing"

	"preflight/internal/config"
)

func TestConnectRejectsInvalidKeepAliveWithoutDialing(t *testing.T) {
	c := New(config.Account{
		ID: "bad", Protocol: "ftp", Host: "127.0.0.1", Port: 21,
		Auth:              config.Auth{Type: "password", Username: "u"},
		KeepAliveInterval: config.KeepAliveIntervalPtr(5),
	}, nil)
	if err := c.Connect(); err == nil || !strings.Contains(err.Error(), "keepalive_interval") {
		t.Fatalf("Connect() = %v, want keepalive_interval validation error", err)
	}
}

// TestSendNoOpSkipsWhenBusy proves a keep-alive tick never blocks behind
// a transfer: with the connection lock held, the probe returns success
// immediately without touching the (nil) connection.
func TestSendNoOpSkipsWhenBusy(t *testing.T) {
	c := New(config.Account{ID: "x"}, nil)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.sendNoOp(); err != nil {
		t.Fatalf("busy tick should skip, got %v", err)
	}
}

func TestSendNoOpWithoutConnectionFails(t *testing.T) {
	c := New(config.Account{ID: "x"}, nil)
	if err := c.sendNoOp(); err == nil {
		t.Fatal("unlocked probe with no connection should fail")
	}
}
