package signin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-system-golib/protocol"
)

// The pact with qits-egress-service is internal/contracts (qits-4803).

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
