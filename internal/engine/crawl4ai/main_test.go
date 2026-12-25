package crawl4ai

import (
	"os"
	"testing"
	"time"
)

// TestMain shortens the retry backoff: the tests exercise the retry paths,
// not the wait between attempts, which made this package's tests sleep.
func TestMain(m *testing.M) {
	retryBaseDelay = time.Millisecond
	os.Exit(m.Run())
}
