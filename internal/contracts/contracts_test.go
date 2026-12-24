// Package contracts_test holds the consumer pacts of the target runner
// (qits-4803): every HTTP call it makes to another qits service, through its
// real client code, against the providers' golden masters.
//
//   - TestOwnPacts: pacts/, rewritten with QITS_GOLDEN_UPDATE=true
//   - TestEveryCallHasAPact: no outbound HTTP call without a pact or a reason
//
// The runner serves no HTTP, so it has no golden masters and verifies no pacts.
// pact-go needs cgo; only this test package imports it, never the binary.
package contracts_test

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/matchers"

	egressgoldenmasters "qits.wohlben.eu/qits-egress-golden-masters"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	networkaccessgoldenmasters "qits.wohlben.eu/qits-network-access-golden-masters"
	observabilitygoldenmasters "qits.wohlben.eu/qits-observability-golden-masters"
	systemgoldenmasters "qits.wohlben.eu/qits-system-golden-masters"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/edge"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/exits"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/otlp"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/session"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/signin"
)

const consumerName = "qits-system-runner-godaemon"

// TestMain trusts httptest's certificate for the process: edge.HTTPFetch sends
// its bearer over https alone, and a pact mock server speaks http (tlsFront).
// crypto/x509 reads SSL_CERT_FILE once, so it is set before the first handshake.
func TestMain(m *testing.M) {
	front := httptest.NewTLSServer(nil)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: front.Certificate().Raw})
	front.Close()
	dir, err := os.MkdirTemp("", "contracts")
	if err == nil {
		file := filepath.Join(dir, "front.pem")
		if err = os.WriteFile(file, cert, 0o600); err == nil {
			err = os.Setenv("SSL_CERT_FILE", file)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func ownPacts(t *testing.T) []contracts.ConsumerPact {
	t.Helper()
	return []contracts.ConsumerPact{systemPact(t), idpPact(t), observabilityPact(t), egressPact(t), networkAccessPact(t), nodesControlPact(t)}
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{
		Pacts: ownPacts(t),
		Excluded: map[string]string{
			"internal/nodemirror.HTTPProbe": "GET /ready, /ready/git and /ready/artifacts of the mirror container this runner" +
				" starts on its own node: only whether the status is 2xx is read, and qits-mirror-node-daemon records no golden masters",
		},
	})
}

// --- qits-system: the registration --------------------------------------------------------------

func systemPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, systemgoldenmasters.FS, "qits-system-goservice")
	register := func(state string, consumes []string, check func(session.Credentials, error) error) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger: contracts.OnEvent("the runner's start"), State: state, OperationID: "registerTarget",
			Client:         "internal/session.Registration.register",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes:       consumes,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return check(session.Registration{}.Ensure(ctx, settings.Settings{
					URL: base, RunnerID: op.Params["runnerId"], RegistrationToken: bearerOf(op), StateDir: t.TempDir(),
				}, session.RegistrationCapabilities{Docker: true, Arch: "amd64", OS: "linux"}))
			},
		}
	}
	client := []string{"clientId", "secret", "tokenUrl", "audience", "socketUrl"}
	registered := func(c session.Credentials, err error) error {
		if err == nil && c.Audience == "" {
			err = errors.New("no audience read")
		}
		return err
	}
	return gm.Pact(t, consumerName, nil,
		register("an unregistered runner", client, registered),
		register("a rotated runner", client, registered),
		register("a registered runner", nil, func(_ session.Credentials, err error) error {
			var e *exits.Error
			if !errors.As(err, &e) || e.Code != exits.RegistrationRefused {
				return fmt.Errorf("want a refused registration, got %v", err)
			}
			return nil
		}),
	)
}

// --- qits-idp: the runner's own bearer ----------------------------------------------------------

func idpPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, idpgoldenmasters.FS, "qits-idp-service")
	mint := func(state string, consumes, exact []string, want error) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger: contracts.OnEvent("the control socket dial"), State: state, OperationID: "issueToken",
			Client: "internal/session.Bearer.Token", Consumes: consumes, Exact: exact,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				b := session.Bearer{Client: session.Credentials{ClientID: op.Params["clientId"],
					Secret: op.Params["clientSecret"], Audience: op.Params["audience"], TokenURL: base + "/idp/token"}}
				if _, err := b.Token(ctx); !errors.Is(err, want) {
					return fmt.Errorf("want %v, got %v", want, err)
				}
				return nil
			},
		}
	}
	return gm.Pact(t, consumerName, nil,
		mint("a commissioned client", []string{"access_token", "expires_in"}, nil, nil),
		// Five of these in a row stop the runner for good: its client is revoked.
		mint("no commissioned client with the given id", []string{"error"}, []string{"error"}, session.ErrClientRefused),
	)
}

// --- qits-observability: the log and the node records -------------------------------------------

// The body is OTLP protobuf, which a pact cannot match, so it holds the request's
// line and headers, as the Java runner's does; internal/otlp decodes the body.
func observabilityPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, observabilitygoldenmasters.FS, "qits-observability-goservice")
	return gm.Pact(t, consumerName, nil, contracts.GoldenRow{
		Trigger: contracts.OnSchedule("the log export interval"), State: "an empty telemetry buffer", OperationID: "exportLogs",
		Client:         "internal/otlp.core.post",
		RequestHeaders: map[string]string{"Authorization": "{authorization}", "Content-Type": "application/x-protobuf"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			w := &warnings{}
			area := otlp.New(runner.Env{
				Settings: settings.Settings{RunnerID: "r1", TelemetryURL: base + settings.TelemetryPath}, Log: slog.New(w),
			}, otlp.Options{Settings: &otlp.Settings{Capacity: 1, Batch: 1, Interval: time.Hour}})
			area.Start(ctx, bearerFor(op))
			slog.New(area.Handler()).Info("the pact ships one line")
			area.Stop(ctx)
			return w.err()
		},
	})
}

// --- qits-egress: the claude login --------------------------------------------------------------

func egressPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, egressgoldenmasters.FS, "qits-egress-service")
	probe := contracts.OnSchedule("claude login probe")
	const held, notHeld = "a claude credential is held", "no claude credential is held"
	header := map[string]string{"Authorization": "{authorization}"}
	put := func(trigger contracts.Trigger, state, mode string, want int) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger: trigger, State: state, OperationID: "putClaudeCredential",
			Client: "internal/signin.httpDoor.Put", RequestHeaders: header, Query: map[string]string{"mode": mode},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				login := signin.ParseCredential(`{"claudeAiOauth":`+string(op.Body)+`}`, nil)
				answer, err := signin.HTTPDoor(base+"/egress", bearerFor(op)).Put(ctx, mode, signin.Body(login))
				if err == nil && answer.Status != want {
					err = fmt.Errorf("want %d, got %d", want, answer.Status)
				}
				return err
			},
		}
	}
	get := func(state string, want protocol.LoginPresence) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger: probe, State: state, OperationID: "getClaudeCredential",
			Client: "internal/signin.httpDoor.Get", RequestHeaders: header, Consumes: []string{"held", "lastRefreshError"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				answer, err := signin.HTTPDoor(base+"/egress", bearerFor(op)).Get(ctx)
				if got := signin.Presence(answer, nil); err == nil && got != want {
					err = fmt.Errorf("want %s, got %s", want, got)
				}
				return err
			},
		}
	}
	return gm.Pact(t, consumerName, nil,
		put(probe, held, signin.ModeAdopt, 409),
		put(probe, notHeld, signin.ModeAdopt, 204),
		// The provider records no mode=replace; with none held its answer is adopt's.
		put(contracts.OnEvent("a claude sign-in"), notHeld, signin.ModeReplace, 204),
		get(held, protocol.LoginPresent),
		get(notHeld, protocol.LoginAbsent),
	)
}

// --- qits-network-access: the node's tunnel -----------------------------------------------------

func networkAccessPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, networkaccessgoldenmasters.FS, "qits-network-access-service")
	round := contracts.OnSchedule("the node tunnel round, every 5 min")
	const client = "internal/edge.HTTPFetch"
	// The provider records neither a caller nor the bearer; the mock still wants one.
	header := map[string]string{"Authorization": "Bearer a-contract-test-bearer"}

	file := gm.Pact(t, consumerName, nil, contracts.GoldenRow{
		Trigger: round, State: "a joined node", OperationID: "getNodeTunnelAnswer", Client: client, RequestHeaders: header,
		Consumes: []string{"peerId", "tunnelIp", "edge.publicKey", "edge.publicAddress", "edge.listenPort",
			"edge.dnsAddress", "edge.tunnelCidr", "edge.mtu", "edge.domain"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			onNode, err := fs.ReadFile(networkaccessgoldenmasters.FS, "golden-masters/"+op.File)
			if err != nil {
				return err
			}
			w, host := &warnings{}, &node{tunnel: string(onNode)}
			f := edge.NewTunnelFile(tlsFront(t, base)+"/network-access", op.Params["targetId"], t.TempDir(), host,
				edge.HTTPFetch("application/json"), testBearer, nil, "", nil, slog.New(w))
			f.Round(ctx)
			if f.State() != "current" {
				return fmt.Errorf("the answer is not the node's own tunnel: %s: %w", f.State(), w.err())
			}
			return nil
		},
	})

	// The binary's download is written by hand: its golden master holds the body but
	// not the ETag, and the runner installs a body only when the ETag is its SHA-256.
	const announced = "an announced private edge"
	op, err := gm.Operation(announced, "getNodeTunnel")
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := gm.Answer(announced, "getNodeTunnel")
	if err != nil {
		t.Fatal(err)
	}
	binary, ok := recorded.(string)
	if !ok {
		t.Fatalf("the recorded binary is a %T", recorded)
	}
	params := map[string]any{}
	for k, v := range op.Params {
		params[k] = v
	}
	digest := edge.Sha256([]byte(binary))
	older := edge.Sha256([]byte("an older qits-node-tunnel"))
	download := func(variant, onNode, installed string, status int, answer func(*consumer.V4ResponseBuilder)) contracts.Row {
		return contracts.Row{
			Trigger: round, State: announced, Params: params, OperationID: op.OperationID, Variant: variant, Client: client,
			Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
				return i.WithRequest(consumer.Method(op.Method), op.Path, func(b *consumer.V4RequestBuilder) {
					b.Header("Authorization", matchers.S(header["Authorization"]))
					b.Header("If-None-Match", etag(onNode))
				}).WillRespondWith(status, answer)
			},
			Call: func(ctx context.Context, base string) error {
				w, host := &warnings{}, &node{digest: onNode}
				edge.NewTunnelUpdate(tlsFront(t, base)+"/network-access", t.TempDir(), host,
					edge.HTTPFetch("application/octet-stream"), testBearer, slog.New(w)).Check(ctx)
				if host.installed != installed {
					return fmt.Errorf("want %q installed, got %q: %w", installed, host.installed, w.err())
				}
				return w.err()
			},
		}
	}
	file.Rows = append(file.Rows,
		// X-Qits-Version is not bound: the runner only logs it, and does without it.
		download("(a newer binary)", older, digest, 200, func(b *consumer.V4ResponseBuilder) {
			b.Header("ETag", etag(digest))
			b.Body("application/octet-stream", []byte(binary))
		}),
		download("(the node's binary is current)", digest, "", 304, func(*consumer.V4ResponseBuilder) {}),
	)
	return file
}

// etag is exactly digest, quoted. Not matchers.S: pact-go would write its quotes escaped.
func etag(digest string) matchers.Matcher {
	return matchers.Term(`"`+digest+`"`, `^"`+digest+`"$`)
}

// node is the host's side of the tunnel: what it runs, and what was installed.
type node struct{ digest, tunnel, installed string }

func (n *node) Digest(context.Context) (string, bool) { return n.digest, true }
func (n *node) Install(_ context.Context, sha string) runner.DockerResult {
	n.installed = sha
	return runner.DockerResult{}
}
func (n *node) Leave(context.Context) runner.DockerResult            { return runner.DockerResult{} }
func (n *node) SharedWithAnotherRunner(context.Context) (bool, bool) { return false, true }
func (n *node) ReadTunnel(context.Context) (string, bool)            { return n.tunnel, true }
func (n *node) InstallTunnel(context.Context, string) runner.DockerResult {
	return runner.DockerResult{}
}
func (n *node) RestoreTunnel(context.Context) runner.DockerResult { return runner.DockerResult{} }

// --- helpers ------------------------------------------------------------------------------------

// tlsFront is an https server before the mock server at base; every request passes unchanged.
func tlsFront(t *testing.T, base string) string {
	target, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(target))
	t.Cleanup(srv.Close)
	return srv.URL
}

func bearerOf(op contracts.Operation) string {
	return strings.TrimPrefix(op.Params["authorization"], "Bearer ")
}

func bearerFor(op contracts.Operation) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return bearerOf(op), nil }
}

func testBearer(context.Context) (string, error) { return "a-contract-test-bearer", nil }

// warnings collects what a client logs at WARN: how the runner says it could not use an answer.
type warnings struct{ lines []string }

func (w *warnings) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (w *warnings) Handle(_ context.Context, r slog.Record) error {
	w.lines = append(w.lines, r.Message)
	return nil
}
func (w *warnings) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *warnings) WithGroup(string) slog.Handler      { return w }

func (w *warnings) err() error {
	if len(w.lines) == 0 {
		return nil
	}
	return errors.New(strings.Join(w.lines, "; "))
}
