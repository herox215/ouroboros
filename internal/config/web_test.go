package config

import (
	"strings"
	"testing"
)

// TestWeb checks the port, user and readiness rules of the web GUI settings.
func TestWeb(t *testing.T) {
	if got := (Web{}).PortOr(); got != DefaultWebPort {
		t.Fatalf("PortOr() = %d, want %d", got, DefaultWebPort)
	}
	if got := (Web{Port: 8080}).PortOr(); got != 8080 {
		t.Fatalf("PortOr(8080) = %d, want 8080", got)
	}
	if (Web{Enabled: true, User: "alice"}).Ready() {
		t.Fatal("web without password reported ready")
	}
	if !(Web{Enabled: true, User: "alice", Password: "hash"}).Ready() {
		t.Fatal("configured web reported not ready")
	}
	for _, port := range []int{0, MinWebPort - 1, MaxWebPort + 1} {
		if err := ValidWebPort(port); err == nil {
			t.Fatalf("ValidWebPort(%d) succeeded", port)
		}
	}
	if err := ValidWebPort(MinWebPort); err != nil {
		t.Fatalf("ValidWebPort(%d): %v", MinWebPort, err)
	}
	for _, user := range []string{"", strings.Repeat("a", 65), "bad\nuser", "bad\x7fuser"} {
		if err := ValidWebUser(user); err == nil {
			t.Fatalf("ValidWebUser(%q) succeeded", user)
		}
	}
	if err := ValidWebUser("alice"); err != nil {
		t.Fatalf("ValidWebUser(alice): %v", err)
	}
}
