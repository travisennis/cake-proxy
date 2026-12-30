// Command cake-proxy relays OpenAI Chat Completions and Responses API requests
// to one upstream provider and records every exchange for inspection in a
// local HTML interface.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/travisennis/cake-proxy/internal/capture"
	"github.com/travisennis/cake-proxy/internal/explain"
	"github.com/travisennis/cake-proxy/internal/proxy"
	"github.com/travisennis/cake-proxy/internal/version"
	"github.com/travisennis/cake-proxy/internal/web"
)

const defaultListen = "127.0.0.1:8787"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "version", "-version", "--version", "-V":
			fmt.Println(version.String())
			return 0
		case "help", "-h", "--help":
			usage(os.Stdout)
			return 0
		case "explain":
			return runExplain(args[1:], os.Stdout, os.Stderr)
		}
	}

	flags := flag.NewFlagSet("cake-proxy", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() { usage(os.Stderr) }
	listen := flags.String("listen", envOr("CAKE_PROXY_LISTEN", defaultListen), "listen address (host:port)")
	upstream := flags.String("upstream", os.Getenv("CAKE_PROXY_UPSTREAM"), "upstream base URL, for example https://opencode.ai/inference/go/openai/v1")
	upstreamCAFile := flags.String("upstream-ca-file", "", "PEM CA bundle to add to system trust for an HTTPS upstream")
	keyEnv := flags.String("upstream-key-env", "", "environment variable holding the upstream credential; replaces the client's credential")
	keyHeader := flags.String("upstream-key-header", "Authorization", "header that carries the upstream credential")
	dataDir := flags.String("data-dir", envOr("CAKE_PROXY_DATA_DIR", defaultDataDir()), "capture store directory; empty keeps records in memory")
	keep := flags.Int("keep", 200, "number of finished exchanges to retain (0 keeps all)")
	maxBodyMB := flags.Int64("max-body-mb", 64, "compatibility default for request admission and body capture, in MiB")
	maxRequestMB := flags.Int64("max-request-mb", 0, "largest request body accepted, in MiB; 0 uses -max-body-mb")
	maxCaptureMB := flags.Int64("max-capture-mb", 0, "largest request or response body retained, in MiB; 0 uses -max-body-mb")
	allowRemote := flags.Bool("allow-remote", false, "allow binding a non-loopback address (the UI has no authentication)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "cake-proxy: unexpected argument %q\n\n", flags.Arg(0))
		usage(os.Stderr)
		return 2
	}
	if strings.TrimSpace(*upstream) == "" {
		fmt.Fprintln(os.Stderr, "cake-proxy: -upstream is required")
		usage(os.Stderr)
		return 2
	}
	maxRequestBytes, maxCaptureBytes, err := resolveLimits(*maxBodyMB, *maxRequestMB, *maxCaptureMB)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cake-proxy:", err)
		return 2
	}
	if *keep < 0 {
		fmt.Fprintln(os.Stderr, "cake-proxy: -keep must be zero or positive")
		return 2
	}
	if err := checkListen(*listen, *allowRemote); err != nil {
		fmt.Fprintln(os.Stderr, "cake-proxy:", err)
		return 2
	}

	upstreamURL, err := url.Parse(*upstream)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cake-proxy: parse upstream: %v\n", err)
		return 2
	}

	upstreamKey := ""
	if *keyEnv != "" {
		upstreamKey = os.Getenv(*keyEnv)
		if upstreamKey == "" {
			fmt.Fprintf(os.Stderr, "cake-proxy: environment variable %s is unset or empty\n", *keyEnv)
			return 2
		}
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	store, err := capture.New(*dataDir, *keep, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cake-proxy:", err)
		return 1
	}

	relay, err := proxy.New(proxy.Options{
		Upstream:          upstreamURL,
		UpstreamKey:       upstreamKey,
		UpstreamKeyHeader: *keyHeader,
		UpstreamCAFile:    *upstreamCAFile,
		Store:             store,
		MaxRequestBytes:   maxRequestBytes,
		MaxCaptureBytes:   maxCaptureBytes,
		Logger:            logger,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "cake-proxy:", err)
		return 2
	}

	ui, err := web.New(store, web.Info{
		Upstream: relay.Upstream(),
		Listen:   *listen,
		DataDir:  *dataDir,
		Keep:     *keep,
	}, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cake-proxy:", err)
		return 1
	}

	mux := http.NewServeMux()
	mux.Handle("/v1/", relay)
	mux.Handle("/v1", relay)
	mux.Handle("/chat/completions", relay)
	mux.Handle("/responses", relay)
	mux.Handle("/", ui)

	var handler http.Handler = mux
	if host, _, err := net.SplitHostPort(*listen); err == nil && isLoopbackHost(host) {
		handler = hostGuard(mux, loopbackHosts(*listen))
	}

	server := &http.Server{
		Addr:              *listen,
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}

	printStartup(*listen, relay.Upstream(), *dataDir, *keep, *keyEnv, *keyHeader, *upstreamCAFile, upstreamKey != "")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errs := make(chan error, 1)
	go func() {
		errs <- server.ListenAndServe()
	}()

	select {
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "cake-proxy:", err)
			return 1
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}
	return 0
}

func runExplain(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("cake-proxy explain", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { explainUsage(stderr) }
	dataDir := flags.String("data-dir", "", "capture store directory; empty is memory-only")
	baseline := flags.String("baseline", "", "eligible earlier exchange id to compare against")
	sessionFile := flags.String("session-file", "", "Cake session transcript JSONL file")
	jsonOut := flags.Bool("json", false, "emit one JSON document instead of text")
	if err := flags.Parse(reorderExplainArgs(args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	dataDirExplicit := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "data-dir" {
			dataDirExplicit = true
		}
	})
	if flags.NArg() != 1 {
		fmt.Fprintln(stderr, "cake-proxy explain: expected one exchange id or record path")
		explainUsage(stderr)
		return 2
	}
	resolvedDataDir := *dataDir
	if !dataDirExplicit {
		resolvedDataDir = envOr("CAKE_PROXY_DATA_DIR", defaultDataDir())
	}
	opts := explain.Options{
		Target:          flags.Arg(0),
		DataDir:         resolvedDataDir,
		DataDirExplicit: dataDirExplicit,
		Baseline:        *baseline,
		SessionFile:     *sessionFile,
		SessionsDir:     defaultCakeSessionsDir(),
		JSON:            *jsonOut,
	}
	if err := explain.Run(opts, stdout); err != nil {
		fmt.Fprintln(stderr, "cake-proxy explain:", err)
		return 1
	}
	return 0
}

// reorderExplainArgs moves flags ahead of positional arguments so explain
// accepts flags on either side of the exchange target, as its usage and the
// README examples show. Unknown flags stay in flag position so Parse reports
// them, and a "--" terminator keeps any following target literal.
func reorderExplainArgs(args []string) []string {
	valueFlags := map[string]bool{
		"data-dir":     true,
		"baseline":     true,
		"session-file": true,
	}
	var flags, positional []string
	sawTerminator := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			sawTerminator = true
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
			trimmed := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
			name, _, hasValue := strings.Cut(trimmed, "=")
			if valueFlags[name] && !hasValue && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		positional = append(positional, arg)
	}
	if sawTerminator {
		flags = append(flags, "--")
	}
	return append(flags, positional...)
}

// resolveLimits maps the compatibility -max-body-mb flag and the independent
// request and capture flags onto byte limits. A zero independent flag inherits
// the compatibility value, so an existing invocation rejects and captures at
// the same size it did before the split.
func resolveLimits(bodyMB, requestMB, captureMB int64) (int64, int64, error) {
	const maxMiB = (1<<63 - 1) >> 20
	if bodyMB <= 0 {
		return 0, 0, errors.New("-max-body-mb must be positive")
	}
	if bodyMB > maxMiB {
		return 0, 0, fmt.Errorf("-max-body-mb must be at most %d", int64(maxMiB))
	}
	if requestMB < 0 {
		return 0, 0, errors.New("-max-request-mb must be zero or positive")
	}
	if captureMB < 0 {
		return 0, 0, errors.New("-max-capture-mb must be zero or positive")
	}
	if requestMB == 0 {
		requestMB = bodyMB
	}
	if captureMB == 0 {
		captureMB = bodyMB
	}
	if requestMB > maxMiB {
		return 0, 0, fmt.Errorf("-max-request-mb must be at most %d", int64(maxMiB))
	}
	if captureMB > maxMiB {
		return 0, 0, fmt.Errorf("-max-capture-mb must be at most %d", int64(maxMiB))
	}
	return requestMB << 20, captureMB << 20, nil
}

func checkListen(listen string, allowRemote bool) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("invalid -listen %q: %w", listen, err)
	}
	if port == "" {
		return fmt.Errorf("invalid -listen %q: missing port", listen)
	}
	if !isLoopbackHost(host) && !allowRemote {
		return fmt.Errorf("refusing to bind %q: the inspector has no authentication; use -allow-remote to override", listen)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return host != "" &&
		(strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback()))
}

// loopbackHosts is the Host header allowlist for a loopback listener. It
// blocks DNS-rebinding pages from reading the inspector over 127.0.0.1.
func loopbackHosts(listen string) map[string]bool {
	allowed := map[string]bool{
		"127.0.0.1": true,
		"localhost": true,
		"::1":       true,
	}
	if host, _, err := net.SplitHostPort(listen); err == nil {
		allowed[strings.ToLower(strings.Trim(host, "[]"))] = true
	}
	return allowed
}

func hostGuard(next http.Handler, allowed map[string]bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if parsed, _, err := net.SplitHostPort(r.Host); err == nil {
			host = parsed
		}
		host = strings.ToLower(strings.Trim(host, "[]"))
		if !allowed[host] {
			http.Error(w, "cake-proxy: unexpected Host header", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func printStartup(listen, upstream, dataDir string, keep int, keyEnv, keyHeader, upstreamCAFile string, keySet bool) {
	base := publicBase(listen)
	retention := "all exchanges kept"
	if keep > 0 {
		retention = fmt.Sprintf("keep %d", keep)
	}
	data := dataDir
	if data == "" {
		data = "(memory only)"
	}
	fmt.Printf("cake-proxy %s\n", version.Version)
	fmt.Printf("  inspector  %s/\n", base)
	fmt.Printf("  upstream   %s\n", upstream)
	if upstreamCAFile != "" {
		fmt.Printf("  upstream CA %s (added to system roots)\n", upstreamCAFile)
	}
	fmt.Printf("  data       %s (%s)\n", data, retention)
	if keySet {
		fmt.Printf("  credential $%s substituted into %s\n", keyEnv, keyHeader)
	} else {
		fmt.Println("  credential forwarded from the client")
	}
	fmt.Println()
	fmt.Println("Point cake at it:")
	if keySet {
		fmt.Println("  export CAKE_PROXY_TOKEN=proxy   # placeholder; the proxy substitutes the real key")
	} else {
		fmt.Println("  export CAKE_PROXY_TOKEN=<your-upstream-api-key>")
	}
	fmt.Println("  # ~/.config/cake/settings.toml")
	fmt.Println("  [[models]]")
	fmt.Println("  name = \"proxied\"")
	fmt.Println("  model = \"<provider-model-id>\"")
	fmt.Printf("  base_url = \"%s/v1\"\n", base)
	fmt.Println("  api_key_env = \"CAKE_PROXY_TOKEN\"")
	fmt.Println("  api_type = \"chat_completions\"   # or \"responses\"")
	if provider := providerForUpstream(upstream); provider != "" {
		fmt.Printf("  provider = \"%s\"\n", provider)
		fmt.Println("  # keep provider explicit: the localhost URL hides the upstream host")
	}
	fmt.Println()
}

// providerForUpstream suggests the provider strategy cake would have inferred
// from the real base URL; pointing cake at the proxy hides that signal. Match
// the parsed hostname rather than the raw URL so a path or query cannot spoof a
// provider and a hostname is matched case-insensitively.
func providerForUpstream(upstream string) string {
	parsed, err := url.Parse(upstream)
	if err != nil {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	switch {
	case host == "opencode.ai" || strings.HasSuffix(host, ".opencode.ai"):
		return "opencode"
	case host == "openrouter.ai" || strings.HasSuffix(host, ".openrouter.ai"):
		return "openrouter"
	default:
		return ""
	}
}

func publicBase(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "http://" + listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func defaultDataDir() string {
	if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
		return filepath.Join(dir, "cake-proxy")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "cake-proxy-data"
	}
	return filepath.Join(home, ".local", "share", "cake-proxy")
}

func defaultCakeSessionsDir() string {
	if dir := os.Getenv("CAKE_DATA_DIR"); dir != "" {
		return filepath.Join(dir, "sessions")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "cake", "sessions")
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func usage(out io.Writer) {
	fmt.Fprintf(out, `cake-proxy - record OpenAI-compatible requests for inspection

Usage:
  cake-proxy -upstream <url> [flags]
  cake-proxy explain <id-or-path> [flags]
  cake-proxy version | -version | --version
  cake-proxy help | -h | --help

The proxy forwards /v1/chat/completions and /v1/responses to the upstream base
URL, streaming server-sent events unchanged, and records every exchange for the
HTML inspector. Mislabeled streams are recognized from a bounded prefix and
relayed as they arrive. Retained stream events are bounded; the final usage
(including reported cache counts) and finish reason are still summarized. The
inspector loads the selected record once and then follows new events by cursor.
It can compare a turn with an earlier related turn and explain a reported cache
drop. Point cake at http://127.0.0.1:8787/v1.

The cake-proxy explain command is a read-only diagnostic over captured
exchanges. It prints the visible prefix diff against an eligible baseline,
cache-token arithmetic with a labeled unchanged-prefix estimate, and optional
committed compaction metadata from a Cake session transcript. It reads only
capture files and, when available, that transcript; it never binds a port,
never calls the network, never writes or prunes files, and never requires Cake.
Run cake-proxy explain -h for its flags and target/baseline rules.

Flags:
  -listen <host:port>          listen address (default %s, $CAKE_PROXY_LISTEN)
  -upstream <url>              upstream base URL ($CAKE_PROXY_UPSTREAM)
  -upstream-ca-file <pem>      add PEM CA certificates to system trust for the
                               HTTPS upstream; chain and hostname checks stay on
  -upstream-key-env <name>     replace the client credential with $<name>
  -upstream-key-header <name>  credential header (default Authorization)
  -data-dir <path>             capture store (default $CAKE_PROXY_DATA_DIR,
                               $XDG_DATA_HOME/cake-proxy, or
                               ~/.local/share/cake-proxy; empty is memory-only)
  -keep <n>                    finished exchanges to retain (default 200; 0 keeps all)
  -max-body-mb <n>             compatibility default for both limits (default 64)
  -max-request-mb <n>          largest request accepted, in MiB (0 uses -max-body-mb)
  -max-capture-mb <n>          largest request or response body retained, in MiB
                               (0 uses -max-body-mb)
  -allow-remote                allow a non-loopback bind (no UI authentication)

Explain flags (cake-proxy explain <id-or-path>):
  -data-dir <path>             capture store for an exchange id target
  -baseline <id>               explicit eligible earlier exchange id
  -session-file <path>         Cake session transcript JSONL file
  -json                        emit one stable JSON document

The request admission limit is checked while reading the client body. A
request over it is rejected locally with 413 and never reaches the upstream;
the rejection is still recorded and its exchange id is returned. The capture
limit only bounds what is stored: a request within admission is forwarded
intact even when only a prefix is retained, and the record is marked request
truncated. -max-body-mb remains shorthand for both limits, so existing
invocations keep the same rejection and capture behavior. Response body
capture also stops at the capture limit.

A disk-backed store writes a redacted start record as soon as an exchange
begins and atomically replaces it when the exchange finishes. A crash leaves
the start record visible as interrupted after restart.

The client credential is forwarded unless -upstream-key-env is set. The real
credential is never written to the capture store; credential headers, including
the configured -upstream-key-header, are redacted. An unparseable query is
omitted from diagnostics, and target URLs in proxy error text are sanitized.

-upstream-ca-file augments the system roots only for the proxy-to-upstream
connection. Use the root CA that anchors the upstream chain, plus an
intermediate only if the upstream omits it; for a self-signed local provider,
include the self-signed certificate. The upstream URL host must still appear
in the certificate, and an HTTP upstream rejects the flag.
`, defaultListen)
}

func explainUsage(out io.Writer) {
	fmt.Fprint(out, `cake-proxy explain - read-only cache-miss diagnosis for one exchange

Usage:
  cake-proxy explain <id-or-path> [flags]

Flags may appear before or after the target; a "--" terminator ends flag
parsing so a target or value starting with a dash stays literal.

Prints the visible prefix diff against an eligible baseline, cache-token
arithmetic with a labeled unchanged-prefix estimate, and optional committed
compaction metadata from a Cake session transcript. The command is read-only:
it never writes, creates, prunes, or locks files, never binds a listener,
never calls the network, and never requires Cake to be installed.

Targets and baselines:
  <id>    reads <data-dir>/exchanges/<id>.json; the data dir follows
          -data-dir, $CAKE_PROXY_DATA_DIR, $XDG_DATA_HOME/cake-proxy, then
          ~/.local/share/cake-proxy. An empty data dir is memory-only and
          cannot be explained.
  <path>  reads one record JSON file directly (absolute, containing a path
          separator, or ending in .json). Baselines resolve from its parent
          directory; -data-dir with a path target is an error.
  Without -baseline, a matching explicit session header selects the latest
  earlier complete exchange automatically. Otherwise no baseline is selected;
  -baseline <id> picks an eligible earlier exchange from the candidate
  directory.

Transcripts:
  -session-file <path>      use that Cake session transcript JSONL file;
  otherwise $CAKE_DATA_DIR/sessions/<session>.jsonl when CAKE_DATA_DIR is set,
  else ~/.local/share/cake/sessions/<session>.jsonl.

Flags:
  -data-dir <path>          capture store for an exchange id target
  -baseline <id>            explicit eligible earlier exchange id
  -session-file <path>      Cake session transcript JSONL file
  -json                     emit one stable JSON document instead of text

Text prints reported usage presence as 0 or unreported and labels the
unchanged-prefix token estimate as an estimate, not proof. JSON is one stable
document with the same evidence; neither form prints raw request/response
bodies, credentials, checkpoint summaries, or transcript content.
`)
}
