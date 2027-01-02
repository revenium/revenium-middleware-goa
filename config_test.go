package revenium

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const (
	keyVariable     = "REVENIUM_API_KEY"
	codeBody        = "madeupcode"
	environmentBody = "madeupenvironment"
	emptyWarning    = "is empty, so usage is not being recorded"
	badKeyWarning   = "cannot be used, so usage is not being recorded"
	noKeyWarning    = "No Revenium API key was found, so usage is not being recorded"
)

func codeKey() string        { return "hak" + "_" + codeBody }
func environmentKey() string { return "hak" + "_" + environmentBody }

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

// newMeterOn returns a new Meter that sends only to the given stand-in.
func newMeterOn(t *testing.T, network *keyRecorder, opts ...Option) *Meter {
	t.Helper()
	opts = append(opts, WithBaseURL("http://metering.invalid"), WithHTTPClient(&http.Client{Transport: network}))
	meter, err := NewMeter(opts...)
	if err != nil {
		t.Fatalf("NewMeter error = %v, want a usable meter", err)
	}
	return meter
}

// sendOne sends one payload through a new Meter. It returns the keys that were
// sent and what was logged.
func sendOne(t *testing.T, opts ...Option) ([]string, string) {
	t.Helper()
	logged := captureLog(t)
	network := &keyRecorder{}
	meter := newMeterOn(t, network, opts...)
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

func wantOneWarning(t *testing.T, logged, text string) {
	t.Helper()
	if got := strings.Count(logged, "[revenium:warn]"); got != 1 {
		t.Errorf("warnings logged = %d, want 1", got)
	}
	if !strings.Contains(logged, text) {
		t.Errorf("the warning does not say %q", text)
	}
}

func wantNothingSent(t *testing.T, keys []string) {
	t.Helper()
	if len(keys) != 0 {
		t.Errorf("records sent = %d, want 0", len(keys))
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

func TestEmptyKeyPassedInCodeRecordsNothing(t *testing.T) {
	environments := map[string]string{"environment key set": environmentKey(), "no environment key": ""}
	passed := map[string][]Option{
		"empty":               {WithAPIKey("")},
		"blank":               {WithAPIKey(" \n ")},
		"good key then empty": {WithAPIKey(codeKey()), WithAPIKey("")},
	}
	for environment, value := range environments {
		for name, opts := range passed {
			t.Run(environment+"/"+name, func(t *testing.T) {
				t.Setenv(keyVariable, value)
				keys, logged := sendOne(t, opts...)
				wantNothingSent(t, keys)
				wantOneWarning(t, logged, emptyWarning)
			})
		}
	}
}

func TestOwnOptionThatSetsAnEmptyKeyRecordsNothing(t *testing.T) {
	t.Setenv(keyVariable, environmentKey())
	keys, logged := sendOne(t, func(c *Config) { c.APIKey = "" })
	wantNothingSent(t, keys)
	wantOneWarning(t, logged, emptyWarning)
}

func TestKeyLeftOutUsesTheEnvironment(t *testing.T) {
	t.Setenv(keyVariable, environmentKey())
	keys, _ := sendOne(t)
	wantSentUnder(t, keys, environmentKey())
}

func TestKeyPassedInCodeWinsOverTheEnvironment(t *testing.T) {
	t.Setenv(keyVariable, environmentKey())
	keys, _ := sendOne(t, WithAPIKey(codeKey()))
	wantSentUnder(t, keys, codeKey())
}

func TestKeyIsTrimmed(t *testing.T) {
	untrimmed := map[string]string{
		"space before":      " " + codeKey(),
		"space behind":      codeKey() + " ",
		"line break before": "\n" + codeKey(),
		"line break behind": codeKey() + "\r\n",
	}
	for name, key := range untrimmed {
		t.Run("passed in code/"+name, func(t *testing.T) {
			unsetKeyVariable(t)
			keys, _ := sendOne(t, WithAPIKey(key))
			wantSentUnder(t, keys, codeKey())
		})
		t.Run("environment/"+name, func(t *testing.T) {
			t.Setenv(keyVariable, key)
			keys, _ := sendOne(t)
			wantSentUnder(t, keys, codeKey())
		})
	}
}

func TestUnusableKeyRecordsNothing(t *testing.T) {
	unusable := map[string]string{
		"other prefix":        "key" + "_" + codeBody,
		"only the hak prefix": "hak" + "_",
		"only the rev prefix": "rev" + "_",
		"space inside":        codeKey() + " " + codeBody,
		"line break inside":   codeKey() + "\n" + codeBody,
		"not ASCII":           codeKey() + "é",
	}
	for name, key := range unusable {
		t.Run("passed in code/"+name, func(t *testing.T) {
			t.Setenv(keyVariable, environmentKey())
			keys, logged := sendOne(t, WithAPIKey(key))
			wantNothingSent(t, keys)
			wantOneWarning(t, logged, badKeyWarning)
		})
		t.Run("environment/"+name, func(t *testing.T) {
			t.Setenv(keyVariable, key)
			keys, logged := sendOne(t)
			wantNothingSent(t, keys)
			wantOneWarning(t, logged, badKeyWarning)
		})
	}
}

func TestAgentRunsOnWithoutAUsableKey(t *testing.T) {
	malformedKey := "key" + "_" + codeBody
	setups := map[string]struct {
		opts    []Option
		warning string
	}{
		"malformed key":   {opts: []Option{WithAPIKey(malformedKey)}, warning: badKeyWarning},
		"no key anywhere": {warning: noKeyWarning},
	}
	for setupName, setup := range setups {
		for callName, call := range allCalls {
			t.Run(setupName+"/"+callName, func(t *testing.T) {
				unsetKeyVariable(t)
				logged := captureLog(t)
				network := &keyRecorder{}
				agent := &meteringAPI{meter: newMeterOn(t, network, setup.opts...)}
				var modelCalls atomic.Int32
				client := claudeClient(t, func(w http.ResponseWriter, r *http.Request) {
					modelCalls.Add(1)
					serveClaudeText(w, r)
				})
				if err := agent.planCall("Anthropic", client, call, textRequest()); err != nil {
					t.Errorf("the model call failed: %v", err)
				}
				agent.meter.Flush()
				if got := modelCalls.Load(); got != 1 {
					t.Errorf("model calls = %d, want 1", got)
				}
				wantNothingSent(t, network.keys)
				wantOneWarning(t, logged.String(), setup.warning)
				wantNoKeyText(t, logged.String())
			})
		}
	}
}

func TestNoKeyAnywhereRecordsNothing(t *testing.T) {
	ownEmptyKey := func(c *Config) { c.APIKey = "" }
	environments := map[string]func(*testing.T){
		"unset": unsetKeyVariable,
		"empty": func(t *testing.T) { t.Setenv(keyVariable, "") },
		"blank": func(t *testing.T) { t.Setenv(keyVariable, " \n ") },
	}
	for name, prepare := range environments {
		for optionName, opts := range map[string][]Option{"option left out": nil, "own option sets an empty key": {ownEmptyKey}} {
			t.Run(name+"/"+optionName, func(t *testing.T) {
				prepare(t)
				logged := captureLog(t)
				network := &keyRecorder{}
				meter := newMeterOn(t, network, opts...)
				wantOneWarning(t, logged.String(), noKeyWarning)
				for range 2 {
					meter.SendAsync(context.Background(), &MeteringPayload{Model: claudeModel})
				}
				meter.Flush()
				wantNothingSent(t, network.keys)
				wantOneWarning(t, logged.String(), noKeyWarning)
			})
		}
	}
}
