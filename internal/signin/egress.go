package signin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/edge"
)

// Door is qits-egress's two Claude credential doors (qits-2665), as the runner
// calls them with its own bearer (role qits:target-runner). Java:
// EgressCredentialDoor.
//
//   - PUT <egress>/api/claude-credential?mode=adopt|replace, the body the
//     claudeAiOauth object of a real login: adopt answers 204 (stored) or 409
//     (one is held already), replace 204;
//   - GET <egress>/api/claude-credential: {held, expiresAt, …, lastRefreshError}, never a token.
//
// A request body carries the login's tokens: it is never logged, and neither
// is an answer's body.
type Door interface {
	// Put is PUT …/api/claude-credential?mode=<mode> with body, a JSON object.
	Put(ctx context.Context, mode, body string) (Answer, error)
	// Get is GET …/api/claude-credential.
	Get(ctx context.Context) (Answer, error)
}

// The PUT's modes.
const (
	// ModeAdopt stores unless one is held.
	ModeAdopt = "adopt"
	// ModeReplace always stores: a fresh sign-in.
	ModeReplace = "replace"
)

// CredentialPath is the doors' path below the egress base.
const (
	CredentialPath    = "/api/claude-credential"
	AgyCredentialPath = "/api/agy-credential"
)

// Answer is a door's answer: the status, and the body of a GET ("" for a PUT).
type Answer struct {
	Status int
	Body   string
}

// The production doors' clocks, as the Java's HttpClient has them.
const (
	doorConnectTimeout = 10 * time.Second
	doorRequestTimeout = 30 * time.Second
	// doorBodyMax bounds a GET's body: a status is a few hundred bytes.
	doorBodyMax = 1 << 20
)

// Bearer is the runner's own bearer, asked once per call. Never log it.
type Bearer func(ctx context.Context) (string, error)

// HTTPDoor is the production doors at base (https://egress.qits.<domain>/egress,
// derived by edge.ApplicationURL), with bearer asked once per call. Redirects
// are never followed: the bearer goes to qits-egress or nowhere.
func HTTPDoor(base string, bearer Bearer) Door {
	return httpDoorAt(base, CredentialPath, bearer)
}

// HTTPAgyDoor is qits-egress's Antigravity (AGY) credential doors at base (qits-5265).
func HTTPAgyDoor(base string, bearer Bearer) Door {
	return httpDoorAt(base, AgyCredentialPath, bearer)
}

func httpDoorAt(base, path string, bearer Bearer) Door {
	return &httpDoor{url: strings.TrimRight(base, "/") + path, bearer: bearer, client: &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: doorConnectTimeout}).DialContext,
			TLSHandshakeTimeout: doorConnectTimeout,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type httpDoor struct {
	url    string
	bearer Bearer
	client *http.Client
}

func (d *httpDoor) Put(ctx context.Context, mode, body string) (Answer, error) {
	if mode != ModeAdopt && mode != ModeReplace {
		return Answer{}, fmt.Errorf("not a claude-credential mode: %s", mode)
	}
	ctx, cancel := context.WithTimeout(ctx, doorRequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, d.url+"?mode="+mode, strings.NewReader(body))
	if err != nil {
		return Answer{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	return d.send(request, false)
}

func (d *httpDoor) Get(ctx context.Context) (Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, doorRequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, d.url, nil)
	if err != nil {
		return Answer{}, err
	}
	request.Header.Set("Accept", "application/json")
	return d.send(request, true)
}

func (d *httpDoor) send(request *http.Request, read bool) (Answer, error) {
	token, err := d.bearer(request.Context())
	if err != nil {
		return Answer{}, fmt.Errorf("no bearer (%s)", plain(err))
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := d.client.Do(request)
	if err != nil {
		return Answer{}, errors.New(plain(err))
	}
	defer response.Body.Close()
	if !read {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, doorBodyMax))
		return Answer{Status: response.StatusCode}, nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, doorBodyMax))
	if err != nil {
		return Answer{}, errors.New(plain(err))
	}
	return Answer{Status: response.StatusCode, Body: string(body)}, nil
}

// plain is an error's words without the request url net/http puts in front:
// what failed, as the Java's exception message says it.
func plain(err error) string {
	var u *url.Error
	if errors.As(err, &u) {
		return u.Err.Error()
	}
	return err.Error()
}

// egressBase is https://egress.qits.<domain>/egress for the server URL, "" when none derives.
func egressBase(serverURL string) string { return edge.ApplicationURL(serverURL, "egress") }
