package sftpclient

import (
	"context"
	"strings"
	"testing"

	"preflight/internal/config"
)

func TestConnectRejectsInvalidKeepAliveWithoutDialing(t *testing.T) {
	c := New(config.Account{
		ID: "bad", Protocol: "sftp", Host: "127.0.0.1", Port: 22,
		Auth:              config.Auth{Type: "password", Username: "u"},
		KeepAliveInterval: config.KeepAliveIntervalPtr(9999),
	}, nil)
	if err := c.Connect(); err == nil || !strings.Contains(err.Error(), "keepalive_interval") {
		t.Fatalf("Connect() = %v, want keepalive_interval validation error", err)
	}
}

func TestProbeWithoutConnectionFails(t *testing.T) {
	c := New(config.Account{ID: "x"}, nil)
	if err := c.probe(); err == nil {
		t.Fatal("probe with no connection should fail")
	}
}

func TestExecCanceledContextUnconnected(t *testing.T) {
	c := New(config.Account{ID: "x"}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Exec(ctx, "echo hi", nil, nil); err == nil {
		t.Fatal("Exec with canceled ctx should fail")
	}
}
