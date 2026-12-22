package toolchain

import (
	"os"
	"testing"
)

// Offline runs must never download a real toolchain by mistake, so send HTTPS
// requests to a closed port. Go doesn't proxy requests to local test servers.
func TestMain(m *testing.M) {
	if os.Getenv("GOLAMBDA_NETWORK_TESTS") == "" {
		os.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	}
	m.Run()
}
