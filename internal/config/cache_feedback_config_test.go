package config

import (
	"strings"
	"testing"
)

func TestCacheFeedbackLanHTTPCompatRequiresEnabledServer(t *testing.T) {
	c := Default()
	c.Origin = "https://emby.example.com"
	c.Exits = []ExitConfig{{Name: "A", Socks: "127.0.0.1:10901"}}
	c.APIExit = "127.0.0.1:10901"
	c.MediaHosts = []string{"media.example.com"}
	c.CacheFeedbackLanHTTPCompat = true
	if err := c.Finalize(); err == nil || !strings.Contains(err.Error(), "cache_feedback_lan_http_compat requires") {
		t.Fatalf("compat without enabled error = %v", err)
	}
	c.CacheFeedbackServerEnabled = true
	c.CacheFeedbackPairingKey = strings.Repeat("k", 32)
	if err := c.Finalize(); err != nil {
		t.Fatalf("compat with enabled and key should validate: %v", err)
	}
	if c.CacheFeedbackListen != "0.0.0.0:8443" {
		t.Fatalf("default listen = %q", c.CacheFeedbackListen)
	}
}
func TestCacheFeedbackPairingKeyMinimumLength(t *testing.T) {
	c := Default()
	c.Origin = "https://emby.example.com"
	c.Exits = []ExitConfig{{Name: "A", Socks: "127.0.0.1:10901"}}
	c.APIExit = "127.0.0.1:10901"
	c.MediaHosts = []string{"media.example.com"}
	c.CacheFeedbackServerEnabled = true
	c.CacheFeedbackPairingKey = strings.Repeat("k", 7)
	if err := c.Finalize(); err == nil || !strings.Contains(err.Error(), "at least 8 characters") {
		t.Fatalf("7-character key error = %v", err)
	}
	c.CacheFeedbackPairingKey = "8charsok"
	if err := c.Finalize(); err != nil {
		t.Fatalf("8-character key should validate: %v", err)
	}
}
