package admin

import "testing"

func TestGenerateCachePairingKey(t *testing.T) {
	a, err := generateCachePairingKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	b, err := generateCachePairingKey()
	if err != nil {
		t.Fatalf("generate second key: %v", err)
	}
	if len(a) < 32 || len(b) < 32 {
		t.Fatalf("generated pairing keys too short: %d / %d", len(a), len(b))
	}
	if a == b {
		t.Fatalf("generated pairing keys unexpectedly equal")
	}
}

func TestCacheFeedbackStatePairingAddress(t *testing.T) {
	env := newAdminTestEnv(t, false)
	st := env.admin.State()
	if st.CacheFeedback.PairingAddress != "http://192.168.3.1:8098" {
		t.Fatalf("pairing address = %q, want http://192.168.3.1:8098", st.CacheFeedback.PairingAddress)
	}
	if st.CacheFeedback.Enabled || st.CacheFeedback.LanHTTPCompat {
		t.Fatalf("new test config should have co-scheduling disabled: %+v", st.CacheFeedback)
	}
}
