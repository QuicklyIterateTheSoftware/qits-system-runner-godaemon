package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// marginSeconds is how long before expiry a token is renewed, at most.
const marginSeconds = 60

// ErrClientRefused is a token endpoint answering invalid_client on 400/401:
// the client is gone, not merely the endpoint down.
var ErrClientRefused = errors.New("client refused")

// Bearer mints and caches the client-credentials access token. Java: Bearer.
// The token is never logged.
type Bearer struct {
	HTTP   *http.Client
	Client Credentials
	Now    func() time.Time

	mu        sync.Mutex
	token     string
	refreshAt time.Time
}

func (b *Bearer) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// Token is a cached token, or a fresh one from the token endpoint
// (client_secret_post). It is renewed at requestedAt + (expires_in - min(60, expires_in/5)) s.
func (b *Bearer) Token(ctx context.Context) (string, error) {
	b.mu.Lock()
	if b.token != "" && b.now().Before(b.refreshAt) {
		t := b.token
		b.mu.Unlock()
		return t, nil
	}
	b.mu.Unlock()
	form := "grant_type=client_credentials&client_id=" + url.QueryEscape(b.Client.ClientID) +
		"&client_secret=" + url.QueryEscape(b.Client.Secret)
	if strings.TrimSpace(b.Client.Audience) != "" {
		form += "&audience=" + url.QueryEscape(b.Client.Audience)
	}
	requestedAt := b.now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.Client.TokenURL, strings.NewReader(form))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	client := b.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("the token endpoint did not answer: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		why := fmt.Sprintf("the token endpoint answered %d for %s", resp.StatusCode, b.Client.ClientID)
		if RefusesTheClient(resp.StatusCode, string(body)) {
			return "", fmt.Errorf("%s (invalid_client): %w", why, ErrClientRefused)
		}
		return "", errors.New(why)
	}
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   *int64 `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return "", fmt.Errorf("the token endpoint answered no JSON: %v", err)
	}
	if strings.TrimSpace(answer.AccessToken) == "" {
		return "", errors.New("the token endpoint answered without an access_token")
	}
	lifetime := int64(300)
	if answer.ExpiresIn != nil {
		lifetime = *answer.ExpiresIn
	}
	margin := min(int64(marginSeconds), lifetime/5)
	b.mu.Lock()
	b.token = answer.AccessToken
	b.refreshAt = requestedAt.Add(time.Duration(lifetime-margin) * time.Second)
	b.mu.Unlock()
	return answer.AccessToken, nil
}

// RefusesTheClient is a 400/401 whose JSON error is invalid_client.
func RefusesTheClient(status int, body string) bool {
	if (status != 400 && status != 401) || strings.TrimSpace(body) == "" {
		return false
	}
	var doc struct {
		Error any `json:"error"`
	}
	if json.Unmarshal([]byte(body), &doc) != nil {
		return false
	}
	return doc.Error == "invalid_client"
}
