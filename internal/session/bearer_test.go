package session

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

type tokenDoor struct {
	srv     *httptest.Server
	calls   atomic.Int32
	form    atomic.Value
	status  int
	body    string
	headers atomic.Value
}

func newTokenDoor(t *testing.T, status int, body string) *tokenDoor {
	d := &tokenDoor{status: status, body: body}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		d.form.Store(string(b))
		d.headers.Store(r.Header.Clone())
		w.WriteHeader(d.status)
		_, _ = io.WriteString(w, d.body)
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func TestATokenIsMintedWithTheClientsPairAndAudienceThenReusedUntilNearExpiry(t *testing.T) {
	d := newTokenDoor(t, 200, `{"access_token":"tok","expires_in":300}`)
	now := time.Unix(1000, 0)
	b := &Bearer{Client: Credentials{ClientID: "id", Secret: "sec", Audience: "aud", TokenURL: d.srv.URL}, Now: func() time.Time { return now }}
	tok, err := b.Token(context.Background())
	if err != nil || tok != "tok" {
		t.Fatal(tok, err)
	}
	if d.form.Load() != "grant_type=client_credentials&client_id=id&client_secret=sec&audience=aud" {
		t.Fatal(d.form.Load())
	}
	if h := d.headers.Load().(http.Header); h.Get("Authorization") != "" || h.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Fatal(h)
	}
	now = now.Add(239 * time.Second)
	_, _ = b.Token(context.Background())
	if d.calls.Load() != 1 {
		t.Fatal("not reused")
	}
	now = now.Add(time.Second)
	_, _ = b.Token(context.Background())
	if d.calls.Load() != 2 {
		t.Fatal("not renewed at expiry minus 60 s")
	}
}

func TestAShortLivedTokenRefreshesAtAFifthOfItsLife(t *testing.T) {
	d := newTokenDoor(t, 200, `{"access_token":"tok","expires_in":50}`)
	now := time.Unix(1000, 0)
	b := &Bearer{Client: Credentials{ClientID: "id", Secret: "s", TokenURL: d.srv.URL}, Now: func() time.Time { return now }}
	_, _ = b.Token(context.Background())
	now = now.Add(39 * time.Second)
	_, _ = b.Token(context.Background())
	now = now.Add(time.Second)
	_, _ = b.Token(context.Background())
	if d.calls.Load() != 2 {
		t.Fatalf("calls %d", d.calls.Load())
	}
}

func TestAPairOutsideTheUnreservedSetIsFormEncoded(t *testing.T) {
	d := newTokenDoor(t, 200, `{"access_token":"tok"}`)
	b := &Bearer{Client: Credentials{ClientID: "a b&c", Secret: "x=y+z", TokenURL: d.srv.URL}}
	_, _ = b.Token(context.Background())
	v, err := url.ParseQuery(d.form.Load().(string))
	if err != nil || v.Get("client_id") != "a b&c" || v.Get("client_secret") != "x=y+z" || v.Has("audience") {
		t.Fatal(d.form.Load())
	}
}

func TestOnlyAnOauthInvalidClientOnA400Or401IsAClientRefusal(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   bool
	}{
		{401, `{"error":"invalid_client"}`, true}, {400, `{"error":"invalid_client"}`, true},
		{403, `{"error":"invalid_client"}`, false}, {401, `{"error":"invalid_grant"}`, false},
		{401, `<html>`, false}, {401, ``, false},
	}
	for _, c := range cases {
		if RefusesTheClient(c.status, c.body) != c.want {
			t.Fatalf("%d %s", c.status, c.body)
		}
	}
}

func TestARefusedClientFailsTheMintWithItsOwnErrorAndAnyOtherRefusalDoesNot(t *testing.T) {
	d := newTokenDoor(t, 401, `{"error":"invalid_client"}`)
	b := &Bearer{Client: Credentials{ClientID: "id", Secret: "s", TokenURL: d.srv.URL}}
	if _, err := b.Token(context.Background()); !errors.Is(err, ErrClientRefused) {
		t.Fatal(err)
	}
	d.status = 503
	if _, err := b.Token(context.Background()); err == nil || errors.Is(err, ErrClientRefused) {
		t.Fatal(err)
	}
}
