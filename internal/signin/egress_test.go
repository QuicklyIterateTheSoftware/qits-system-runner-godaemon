package signin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// EgressCredentialPactTest, without pact-go (it needs cgo, which the build
// lacks): the Java consumer pact with qits-egress-service, copied verbatim to
// testdata/qits-system-runner-daemon_qits-egress-service.json, is replayed
// interaction by interaction against an httptest server that answers what the
// pact records and refuses any request that is not exactly the recorded one:
// method, path, query, the recorded headers' values, and the body (as JSON).
// The Go consumer code drives each call the way the Java test does: the
// hand-over's PUT through ParseCredential and Body, the login state's GET
// through Presence.

const pactFile = "testdata/qits-system-runner-daemon_qits-egress-service.json"

type pactInteraction struct {
	Description    string `json:"description"`
	Key            string `json:"key"`
	ProviderStates []struct {
		Name   string            `json:"name"`
		Params map[string]string `json:"params"`
	} `json:"providerStates"`
	Request struct {
		Method  string              `json:"method"`
		Path    string              `json:"path"`
		Query   map[string][]string `json:"query"`
		Headers map[string][]string `json:"headers"`
		Body    *struct {
			Content json.RawMessage `json:"content"`
		} `json:"body"`
	} `json:"request"`
	Response struct {
		Status  int                 `json:"status"`
		Headers map[string][]string `json:"headers"`
		Body    *struct {
			Content json.RawMessage `json:"content"`
		} `json:"body"`
	} `json:"response"`
}

func loadPact(t *testing.T) []pactInteraction {
	t.Helper()
	b, err := os.ReadFile(pactFile)
	if err != nil {
		t.Fatal(err)
	}
	var pact struct {
		Consumer     struct{ Name string } `json:"consumer"`
		Provider     struct{ Name string } `json:"provider"`
		Interactions []pactInteraction     `json:"interactions"`
	}
	if err := json.Unmarshal(b, &pact); err != nil {
		t.Fatal(err)
	}
	if pact.Consumer.Name != "qits-system-runner-daemon" || pact.Provider.Name != "qits-egress-service" {
		t.Fatal(pact.Consumer, pact.Provider)
	}
	if len(pact.Interactions) != 4 {
		t.Fatalf("all four rows: %d", len(pact.Interactions))
	}
	return pact.Interactions
}

// replay serves interaction i: a request that is not exactly the recorded one answers 599 and fails the test.
func replay(t *testing.T, i pactInteraction) (*httptest.Server, *int) {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		var wrong []string
		if r.Method != i.Request.Method {
			wrong = append(wrong, "method "+r.Method)
		}
		if r.URL.Path != i.Request.Path {
			wrong = append(wrong, "path "+r.URL.Path)
		}
		query := map[string][]string(r.URL.Query())
		if len(query) == 0 {
			query = nil
		}
		if !reflect.DeepEqual(query, i.Request.Query) {
			wrong = append(wrong, "query "+r.URL.RawQuery)
		}
		for name, values := range i.Request.Headers {
			if !reflect.DeepEqual(r.Header.Values(name), values) {
				wrong = append(wrong, "header "+name)
			}
		}
		if i.Request.Body == nil {
			if len(body) != 0 {
				wrong = append(wrong, "a body")
			}
		} else {
			var want, got any
			_ = json.Unmarshal(i.Request.Body.Content, &want)
			if json.Unmarshal(body, &got) != nil || !reflect.DeepEqual(want, got) {
				wrong = append(wrong, "body")
			}
		}
		if len(wrong) > 0 {
			t.Errorf("%s (%s): not the recorded request: %v", i.Description, i.Key, wrong)
			w.WriteHeader(599)
			return
		}
		for name, values := range i.Response.Headers {
			for _, v := range values {
				w.Header().Add(name, v)
			}
		}
		w.WriteHeader(i.Response.Status)
		if i.Response.Body != nil {
			_, _ = w.Write(i.Response.Body.Content)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// stateBearer is the provider state's bearer, without its scheme, as the Java's door takes it.
func stateBearer(i pactInteraction) Bearer {
	token := strings.TrimPrefix(i.ProviderStates[0].Params["authorization"], "Bearer ")
	return func(context.Context) (string, error) { return token, nil }
}

func interaction(t *testing.T, operation, state string) pactInteraction {
	t.Helper()
	for _, i := range loadPact(t) {
		if strings.HasSuffix(i.Description, operation) && i.ProviderStates[0].Name == state {
			return i
		}
	}
	t.Fatalf("no %s for %q", operation, state)
	return pactInteraction{}
}

// adopt is the hand-over's PUT: a .credentials.json holding the recorded login, read and turned into the body as a tick does.
func adopt(t *testing.T, i pactInteraction) int {
	t.Helper()
	srv, calls := replay(t, i)
	login := ParseCredential(`{"claudeAiOauth":`+string(i.Request.Body.Content)+`}`, nil)
	if login.Kind != KindReal {
		t.Fatal(login.Kind)
	}
	answer, err := HTTPDoor(srv.URL+"/egress", stateBearer(i)).Put(context.Background(), ModeAdopt, Body(login))
	if err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatal(*calls)
	}
	return answer.Status
}

func state(t *testing.T, i pactInteraction) protocol.LoginPresence {
	t.Helper()
	srv, calls := replay(t, i)
	answer, err := HTTPDoor(srv.URL+"/egress", stateBearer(i)).Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatal(*calls)
	}
	return Presence(answer, nil)
}

// Pact row 4dcf15e3: putClaudeCredential, "a claude credential is held" -> 409.
func TestPactAnAdoptionWhileOneIsHeldIsAConflict(t *testing.T) {
	if got := adopt(t, interaction(t, "putClaudeCredential", "a claude credential is held")); got != 409 {
		t.Fatal(got)
	}
}

// Pact row 3991ac83: putClaudeCredential, "no claude credential is held" -> 204.
func TestPactAnAdoptionWhileNoneIsHeldIsStored(t *testing.T) {
	if got := adopt(t, interaction(t, "putClaudeCredential", "no claude credential is held")); got != 204 {
		t.Fatal(got)
	}
}

// Pact row a09fd2f0: getClaudeCredential, "a claude credential is held" -> PRESENT.
func TestPactAHeldLoginWithNoRefreshErrorReadsPresent(t *testing.T) {
	if got := state(t, interaction(t, "getClaudeCredential", "a claude credential is held")); got != protocol.LoginPresent {
		t.Fatal(got)
	}
}

// Pact row 8c626990: getClaudeCredential, "no claude credential is held" -> ABSENT.
func TestPactNoHeldLoginReadsAbsent(t *testing.T) {
	if got := state(t, interaction(t, "getClaudeCredential", "no claude credential is held")); got != protocol.LoginAbsent {
		t.Fatal(got)
	}
}

// The requests whole, as the Java's HttpClient sends them: the method, the
// path below the base, the mode, the bearer, the content type, the body.
func TestTheDoorsSendExactlyTheseRequests(t *testing.T) {
	type seen struct {
		method, uri, authorization, contentType, accept, body string
	}
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, seen{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Content-Type"),
			r.Header.Get("Accept"), string(b)})
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"held":true,"lastRefreshError":null}`))
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	asked := 0
	door := HTTPDoor(srv.URL+"/egress/", func(context.Context) (string, error) { asked++; return "tok-1", nil })
	if a, err := door.Put(context.Background(), ModeReplace, `{"accessToken":"a"}`); err != nil || a.Status != 204 || a.Body != "" {
		t.Fatal(a, err)
	}
	if a, err := door.Get(context.Background()); err != nil || a.Status != 200 || a.Body != `{"held":true,"lastRefreshError":null}` {
		t.Fatal(a, err)
	}
	want := []seen{
		{"PUT", "/egress/api/claude-credential?mode=replace", "Bearer tok-1", "application/json", "", `{"accessToken":"a"}`},
		{"GET", "/egress/api/claude-credential", "Bearer tok-1", "", "application/json", ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("\nwant %+v\ngot  %+v", want, got)
	}
	if asked != 2 {
		t.Fatal("the bearer is asked once per call:", asked)
	}
	if _, err := door.Put(context.Background(), "steal", "{}"); err == nil || len(got) != 2 {
		t.Fatal("an unknown mode is refused before any request")
	}
}

func TestARedirectIsNeverFollowedSoTheBearerGoesNowhereElse(t *testing.T) {
	elsewhere := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere++ }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	a, err := HTTPDoor(srv.URL, func(context.Context) (string, error) { return "tok-1", nil }).Get(context.Background())
	if err != nil || a.Status != http.StatusTemporaryRedirect || elsewhere != 0 {
		t.Fatal(a, err, elsewhere)
	}
	if Presence(a, nil) != protocol.LoginUnknown {
		t.Fatal("a redirect is no answer")
	}
}

func TestNoBearerMeansNoRequestAndNoErrorCarriesTheBearer(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	door := HTTPDoor(srv.URL, func(context.Context) (string, error) { return "", errors.New("not registered yet") })
	if _, err := door.Get(context.Background()); err == nil || err.Error() != "no bearer (not registered yet)" || calls != 0 {
		t.Fatal(err, calls)
	}
	srv.Close()
	secret := "tok-secret-bearer-1234"
	_, err := HTTPDoor(srv.URL, func(context.Context) (string, error) { return secret, nil }).Put(context.Background(), ModeAdopt, `{"accessToken":"`+realAccess+`"}`)
	if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), realAccess) ||
		strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("a closed server is an error with neither secret nor url: %v", err)
	}
}

func TestTheEgressBaseDerivesFromTheServerURLAsNetworkAccessDoes(t *testing.T) {
	if got := egressBase("https://system.qits.example.eu"); got != "https://egress.qits.example.eu/egress" {
		t.Fatal(got)
	}
	if got := egressBase("http://localhost:8080"); got != "" {
		t.Fatal(got)
	}
}

func TestPresenceReadsAStatus(t *testing.T) {
	for _, c := range []struct {
		answer Answer
		want   protocol.LoginPresence
	}{
		{Answer{200, heldBody("")}, protocol.LoginPresent},
		{Answer{200, heldBody("invalid_grant")}, protocol.LoginAbsent},
		{Answer{200, notHeldBody}, protocol.LoginAbsent},
		{Answer{200, `{"held":"yes"}`}, protocol.LoginAbsent},
		{Answer{200, `not json`}, protocol.LoginUnknown},
		{Answer{200, `[]`}, protocol.LoginUnknown},
		{Answer{503, ""}, protocol.LoginUnknown},
	} {
		if got := Presence(c.answer, nil); got != c.want {
			t.Errorf("%+v: %s", c.answer, got)
		}
	}
}
