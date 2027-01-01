package revenium

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
)

const (
	keyVariable     = "REVENIUM_API_KEY"
	codeBody        = "madeupcode"
	environmentBody = "madeupenvironment"
)

// keyRecorder stands in for the network and keeps the key of each request.
type keyRecorder struct {
	mu   sync.Mutex
	keys []string
}

func (k *keyRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.keys = append(k.keys, req.Header.Get("x-api-key"))
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	out := &bytes.Buffer{}
	before := log.Writer()
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(before) })
	return out
}

func unsetKeyVariable(t *testing.T) {
	t.Helper()
	t.Setenv(keyVariable, "")
	if err := os.Unsetenv(keyVariable); err != nil {
		t.Fatal(err)
	}
}

// sendOne sends one payload through a new Meter. It returns the keys that were
// sent and what was logged.
func sendOne(t *testing.T, opts ...Option) ([]string, string) {
	t.Helper()
	logged := captureLog(t)
	network := &keyRecorder{}
	opts = append(opts, WithBaseURL("http://metering.invalid"), WithHTTPClient(&http.Client{Transport: network}))
	meter, err := NewMeter(opts...)
	if err != nil {
		t.Fatalf("NewMeter error = %v, want a usable meter", err)
	}
	meter.SendAsync(context.Background(), &MeteringPayload{Model: claudeModel})
	meter.Flush()
	wantNoKeyText(t, logged.String())
	return network.keys, logged.String()
}

func wantNoKeyText(t *testing.T, logged string) {
	t.Helper()
	if strings.Contains(logged, codeBody) || strings.Contains(logged, environmentBody) {
		t.Error("the log holds key text")
	}
}

func wantSentUnder(t *testing.T, keys []string, want string) {
	t.Helper()
	if len(keys) != 1 {
		t.Fatalf("records sent = %d, want 1", len(keys))
	}
	if keys[0] != want {
		t.Error("the record was not sent under the expected key")
	}
}

func TestBothKeyFormatsRecord(t *testing.T) {
	for _, prefix := range []string{"hak", "rev"} {
		t.Run(prefix, func(t *testing.T) {
			unsetKeyVariable(t)
			key := prefix + "_" + codeBody
			keys, _ := sendOne(t, WithAPIKey(key))
			wantSentUnder(t, keys, key)
		})
	}
}
