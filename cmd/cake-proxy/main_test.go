package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunRejectsMissingUpstreamCA(t *testing.T) {
	readStderr, writeStderr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = writeStderr
	code := run([]string{
		"-upstream", "https://upstream.test",
		"-upstream-ca-file", filepath.Join(t.TempDir(), "missing.pem"),
		"-data-dir", "",
	})
	os.Stderr = old
	writeStderr.Close()
	output, err := io.ReadAll(readStderr)
	if err != nil {
		t.Fatal(err)
	}
	if code != 2 {
		t.Fatalf("exit code = %d, stderr = %s", code, output)
	}
	for _, want := range []string{"read -upstream-ca-file", "missing.pem"} {
		if !strings.Contains(string(output), want) {
			t.Fatalf("stderr missing %q: %s", want, output)
		}
	}
}

func TestResolveLimits(t *testing.T) {
	cases := []struct {
		body, request, capture int64
		wantRequest            int64
		wantCapture            int64
	}{
		{body: 64, wantRequest: 64 << 20, wantCapture: 64 << 20},
		{body: 10, request: 20, wantRequest: 20 << 20, wantCapture: 10 << 20},
		{body: 10, capture: 5, wantRequest: 10 << 20, wantCapture: 5 << 20},
		{body: 1, request: 2, capture: 3, wantRequest: 2 << 20, wantCapture: 3 << 20},
	}
	for _, tc := range cases {
		request, capture, err := resolveLimits(tc.body, tc.request, tc.capture)
		if err != nil {
			t.Fatalf("resolveLimits(%d, %d, %d): %v", tc.body, tc.request, tc.capture, err)
		}
		if request != tc.wantRequest || capture != tc.wantCapture {
			t.Errorf("resolveLimits(%d, %d, %d) = %d, %d; want %d, %d", tc.body, tc.request, tc.capture, request, capture, tc.wantRequest, tc.wantCapture)
		}
	}
	for _, tc := range []struct{ body, request, capture int64 }{
		{body: 0},
		{body: 1, request: -1},
		{body: 1, capture: -1},
		{body: 1 << 50},
		{body: 1, request: 1 << 50},
		{body: 1, capture: 1 << 50},
	} {
		if _, _, err := resolveLimits(tc.body, tc.request, tc.capture); err == nil {
			t.Errorf("resolveLimits(%d, %d, %d) accepted invalid limits", tc.body, tc.request, tc.capture)
		}
	}
}

func TestUsageMentionsUpstreamCAFile(t *testing.T) {
	var out bytes.Buffer
	usage(&out)
	for _, want := range []string{
		"-upstream-ca-file <pem>",
		"chain and hostname checks stay on",
		"rejects the flag",
		"-max-request-mb <n>",
		"-max-capture-mb <n>",
		"never reaches the upstream",
		"record is marked request",
		"start record visible as interrupted",
		"$XDG_DATA_HOME/cake-proxy",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("usage missing %q:\n%s", want, out.String())
		}
	}
}

func TestUsageMentionsExplain(t *testing.T) {
	var out bytes.Buffer
	usage(&out)
	for _, want := range []string{
		"cake-proxy explain <id-or-path> [flags]",
		"read-only diagnostic",
		"never binds a port",
		"never calls the network",
		"requires Cake",
		"Explain flags",
		"-baseline <id>",
		"-session-file <path>",
		"-json",
		"$XDG_DATA_HOME/cake-proxy",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("usage missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	explainUsage(&out)
	for _, want := range []string{
		"cake-proxy explain <id-or-path> [flags]",
		"read-only",
		"never binds a listener",
		"never calls the network",
		"never requires Cake",
		"Targets and baselines",
		"Transcripts",
		"-session-file <path>",
		"-json",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("explain usage missing %q:\n%s", want, out.String())
		}
	}
}

func TestRunExplainFlagWiring(t *testing.T) {
	root := t.TempDir()
	exchanges := filepath.Join(root, "exchanges")
	if err := os.MkdirAll(exchanges, 0o700); err != nil {
		t.Fatal(err)
	}
	record := `{"id":"target","state":"complete","api":"chat_completions","model":"m","upstream_url":"https://api.test/v1/chat/completions","request_body":{"json":{"model":"m","messages":[]}},"usage":{"input_tokens":100,"cached_input_tokens":50}}`
	if err := os.WriteFile(filepath.Join(exchanges, "target.json"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runExplain([]string{"-data-dir", root, "-json", "target"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
	}
	for _, want := range []string{
		`"exchange_id": "target"`,
		`"input_tokens": 100`,
		`"cached_input_tokens": 50`,
		`"compaction": {`,
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("explain JSON missing %q:\n%s", want, stdout.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	if code := runExplain(nil, &stdout, &stderr); code != 2 {
		t.Fatalf("missing target exit code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "expected one exchange id or record path") {
		t.Fatalf("missing target stderr = %s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runExplain([]string{"target", "-data-dir", root, "-json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("flags after target exit code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"exchange_id": "target"`) {
		t.Fatalf("flags after target JSON = %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	targetPath := filepath.Join(exchanges, "target.json")
	if code := runExplain([]string{"-data-dir", root, targetPath}, &stdout, &stderr); code != 1 {
		t.Fatalf("path target with data dir exit code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "-data-dir cannot be combined with a record path target") {
		t.Fatalf("path target stderr = %s", stderr.String())
	}
}

func TestReorderExplainArgs(t *testing.T) {
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"target", "-json"}, []string{"-json", "target"}},
		{[]string{"target", "-baseline", "base", "-json"}, []string{"-baseline", "base", "-json", "target"}},
		{[]string{"-data-dir=root", "target"}, []string{"-data-dir=root", "target"}},
		{[]string{"target", "--json", "-session-file", "s.jsonl"}, []string{"--json", "-session-file", "s.jsonl", "target"}},
		{[]string{"-json", "--", "-target"}, []string{"-json", "--", "-target"}},
		{[]string{"target", "-unknown", "value"}, []string{"-unknown", "target", "value"}},
	}
	for _, tc := range cases {
		got := reorderExplainArgs(tc.args)
		if strings.Join(got, " ") != strings.Join(tc.want, " ") {
			t.Errorf("reorderExplainArgs(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestDefaultCakeSessionsDir(t *testing.T) {
	cakeDir := filepath.Join(t.TempDir(), "cake")
	t.Setenv("CAKE_DATA_DIR", cakeDir)
	if got, want := defaultCakeSessionsDir(), filepath.Join(cakeDir, "sessions"); got != want {
		t.Fatalf("defaultCakeSessionsDir() = %q, want %q", got, want)
	}

	home := t.TempDir()
	t.Setenv("CAKE_DATA_DIR", "")
	t.Setenv("HOME", home)
	if got, want := defaultCakeSessionsDir(), filepath.Join(home, ".local", "share", "cake", "sessions"); got != want {
		t.Fatalf("defaultCakeSessionsDir() fallback = %q, want %q", got, want)
	}
}

func TestPublicBase(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:8787": "http://127.0.0.1:8787",
		":8787":          "http://127.0.0.1:8787",
		"0.0.0.0:9000":   "http://127.0.0.1:9000",
		"[::1]:8787":     "http://[::1]:8787",
	}
	for listen, want := range cases {
		if got := publicBase(listen); got != want {
			t.Errorf("publicBase(%q) = %q, want %q", listen, got, want)
		}
	}
}

func TestProviderForUpstream(t *testing.T) {
	cases := map[string]string{
		"https://opencode.ai/inference/go/openai/v1":   "opencode",
		"https://OPENCODE.AI/inference/go/openai/v1":   "opencode",
		"https://api.opencode.ai/v1":                   "opencode",
		"https://openrouter.ai/api/v1":                 "openrouter",
		"https://api.openrouter.ai/api/v1":             "openrouter",
		"https://api.example.test/v1":                  "",
		"https://evil.example/opencode.ai/v1":          "",
		"https://openrouter.ai.evil.example/api/v1":    "",
		"https://api.example.test/v1?host=opencode.ai": "",
	}
	for upstream, want := range cases {
		if got := providerForUpstream(upstream); got != want {
			t.Errorf("providerForUpstream(%q) = %q, want %q", upstream, got, want)
		}
	}
}

func TestHostGuard(t *testing.T) {
	handler := hostGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), loopbackHosts("127.0.0.1:8787"))

	cases := map[string]int{
		"127.0.0.1:8787": http.StatusNoContent,
		"localhost:8787": http.StatusNoContent,
		"[::1]:8787":     http.StatusNoContent,
		"127.0.0.1":      http.StatusNoContent,
		"evil.example":   http.StatusMisdirectedRequest,
	}
	for host, want := range cases {
		request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/", nil)
		request.Host = host
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Errorf("Host %q = %d, want %d", host, response.Code, want)
		}
	}
}

func TestCheckListen(t *testing.T) {
	cases := []struct {
		listen      string
		allowRemote bool
		ok          bool
	}{
		{"127.0.0.1:8787", false, true},
		{"localhost:8787", false, true},
		{"[::1]:8787", false, true},
		{":8787", false, false},
		{"0.0.0.0:8787", false, false},
		{"0.0.0.0:8787", true, true},
		{"nonsense", false, false},
	}
	for _, tc := range cases {
		err := checkListen(tc.listen, tc.allowRemote)
		if (err == nil) != tc.ok {
			t.Errorf("checkListen(%q, %v) = %v, want ok=%v", tc.listen, tc.allowRemote, err, tc.ok)
		}
	}
}
