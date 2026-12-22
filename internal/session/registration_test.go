package session

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/exits"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/settings"
)

const clientAnswer = `{"clientId":"target-abc","secret":"s3cr3t","tokenUrl":"https://idp.example/token","audience":"qits","socketUrl":"https://qits.example/system/targets/socket"}`

type registerDoor struct {
	srv    *httptest.Server
	calls  atomic.Int32
	status int
	body   string
	auth   atomic.Value
	path   atomic.Value
	sent   atomic.Value
}

func newRegisterDoor(t *testing.T, status int, body string) *registerDoor {
	d := &registerDoor{status: status, body: body}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.calls.Add(1)
		d.auth.Store(r.Header.Get("Authorization"))
		d.path.Store(r.URL.Path)
		b, _ := io.ReadAll(r.Body)
		d.sent.Store(string(b))
		w.WriteHeader(d.status)
		_, _ = io.WriteString(w, d.body)
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func regSettings(t *testing.T, url, token string) settings.Settings {
	return settings.Settings{URL: url, RunnerID: "abc12345xyz", RegistrationToken: token, StateDir: t.TempDir(),
		Timing: settings.DefaultTiming()}
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	var e *exits.Error
	if !errors.As(err, &e) {
		t.Fatalf("not an exit: %v", err)
	}
	return e.Code
}

func TestAFirstStartRegistersWithTheTokenAsBearerAndWritesTheClientOwnerOnly(t *testing.T) {
	d := newRegisterDoor(t, 200, clientAnswer)
	s := regSettings(t, d.srv.URL, "reg-token")
	c, err := Registration{}.Ensure(context.Background(), s, RegistrationCapabilities{Docker: true, Arch: "amd64", OS: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	if d.auth.Load() != "Bearer reg-token" {
		t.Fatalf("auth %v", d.auth.Load())
	}
	if d.path.Load() != "/system/api/targets/abc12345xyz/register" {
		t.Fatalf("path %v", d.path.Load())
	}
	if want := `{"capabilities":{"docker":true,"arch":"amd64","os":"linux","labels":{}}}`; d.sent.Load() != want {
		t.Fatalf("body %v", d.sent.Load())
	}
	if c.ClientID != "target-abc" || c.RegisteredWith != TokenHash("reg-token") {
		t.Fatalf("client %+v", c)
	}
	info, err := os.Stat(filepath.Join(s.StateDir, ClientFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("client.json %v %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(s.StateDir, ClientFile+".tmp")); err == nil {
		t.Fatal("the temp file stayed")
	}
	if strings.Contains(c.String(), "s3cr3t") {
		t.Fatal("the client prints its secret")
	}
}

func TestAStoredClientIsUsedAndTheDoorIsNotCalledAgain(t *testing.T) {
	d := newRegisterDoor(t, 200, clientAnswer)
	s := regSettings(t, d.srv.URL, "reg-token")
	if _, err := (Registration{}).Ensure(context.Background(), s, RegistrationCapabilities{}); err != nil {
		t.Fatal(err)
	}
	s.RegistrationToken = ""
	if _, err := (Registration{}).Ensure(context.Background(), s, RegistrationCapabilities{}); err != nil {
		t.Fatal(err)
	}
	s.RegistrationToken = "reg-token"
	if _, err := (Registration{}).Ensure(context.Background(), s, RegistrationCapabilities{}); err != nil {
		t.Fatal(err)
	}
	if d.calls.Load() != 1 {
		t.Fatalf("calls %d", d.calls.Load())
	}
}

func TestANewTokenIsARotationAndRegistersAgain(t *testing.T) {
	d := newRegisterDoor(t, 200, clientAnswer)
	s := regSettings(t, d.srv.URL, "first")
	_, _ = Registration{}.Ensure(context.Background(), s, RegistrationCapabilities{})
	s.RegistrationToken = "second"
	c, err := Registration{}.Ensure(context.Background(), s, RegistrationCapabilities{})
	if err != nil || d.calls.Load() != 2 || c.RegisteredWith != TokenHash("second") {
		t.Fatalf("%v %d %+v", err, d.calls.Load(), c)
	}
}

func TestAnUnregisteredRunnerWithNoTokenIsMisconfiguredAndNamesTheVariable(t *testing.T) {
	s := regSettings(t, "http://127.0.0.1:1", "")
	_, err := Registration{}.Ensure(context.Background(), s, RegistrationCapabilities{})
	if exitCode(t, err) != exits.Misconfigured || !strings.Contains(err.Error(), "QITS_SYSTEM_RUNNER_REGISTRATION_TOKEN is not set") {
		t.Fatal(err)
	}
}

func TestARefusalIsExitFiveWithTheBodyQuoted(t *testing.T) {
	d := newRegisterDoor(t, 403, "token\n  spent")
	_, err := Registration{}.Ensure(context.Background(), regSettings(t, d.srv.URL, "t"), RegistrationCapabilities{})
	if exitCode(t, err) != exits.RegistrationRefused || err.Error() != `qits-targets refused the registration (403): "token spent"` {
		t.Fatal(err)
	}
}

func TestAServerErrorIsWorthARestartNotARefusal(t *testing.T) {
	d := newRegisterDoor(t, 502, "bad gateway")
	_, err := Registration{}.Ensure(context.Background(), regSettings(t, d.srv.URL, "t"), RegistrationCapabilities{})
	if exitCode(t, err) != exits.Unreachable {
		t.Fatal(err)
	}
}

func TestAnUnreachableHostIsExitThree(t *testing.T) {
	_, err := Registration{}.Ensure(context.Background(), regSettings(t, "http://127.0.0.1:1", "t"), RegistrationCapabilities{})
	if exitCode(t, err) != exits.Unreachable || !strings.HasPrefix(err.Error(), "could not reach http://127.0.0.1:1/system/api/targets/") {
		t.Fatal(err)
	}
}

func TestAnAnswerThatIsNotAClientIsExitSix(t *testing.T) {
	d := newRegisterDoor(t, 200, `{"clientId":"x"}`)
	_, err := Registration{}.Ensure(context.Background(), regSettings(t, d.srv.URL, "t"), RegistrationCapabilities{})
	if exitCode(t, err) != exits.BadCredentials {
		t.Fatal(err)
	}
}

func TestAStoredFileThatIsNotAClientIsStateUnusable(t *testing.T) {
	s := regSettings(t, "http://127.0.0.1:1", "")
	_ = os.WriteFile(filepath.Join(s.StateDir, ClientFile), []byte("{not json"), 0o600)
	_, err := Registration{}.Ensure(context.Background(), s, RegistrationCapabilities{})
	if exitCode(t, err) != exits.BadCredentials || !strings.Contains(err.Error(), "delete it and start again with a fresh registration token") {
		t.Fatal(err)
	}
}

func TestTheClientsUrlsAreChecked(t *testing.T) {
	for _, bad := range []string{
		`{"clientId":"a","secret":"b","tokenUrl":"ftp://x/t","socketUrl":"wss://x/s"}`,
		`{"clientId":"a","secret":"b","tokenUrl":"https://x/t","socketUrl":"tcp://x/s"}`,
		`{"clientId":"a","secret":"","tokenUrl":"https://x/t","socketUrl":"wss://x/s"}`,
	} {
		if _, err := ParseCredentials([]byte(bad), ""); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	if WebsocketURL("https://h/s") != "wss://h/s" || WebsocketURL("HTTP://h/s") != "ws://h/s" || WebsocketURL("wss://h") != "wss://h" {
		t.Fatal("websocket url")
	}
}
