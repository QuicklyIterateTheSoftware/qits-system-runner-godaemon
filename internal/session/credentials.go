package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// ClientFile is the registered client's file below the state directory.
const ClientFile = "client.json"

// Credentials is the client qits-system registered this runner as, kept in
// <stateDir>/client.json (0600). Java: ClientCredentials. Its String never
// prints the secret.
type Credentials struct {
	ClientID  string `json:"clientId"`
	Secret    string `json:"secret"`
	TokenURL  string `json:"tokenUrl"`
	Audience  string `json:"audience"`
	SocketURL string `json:"socketUrl"`
	// RegisteredWith is the SHA-256 hex of the registration token that made it.
	RegisteredWith string `json:"registeredWith"`
}

func (c Credentials) String() string {
	return "ClientCredentials[clientId=" + c.ClientID + ", socketUrl=" + c.SocketURL + "]"
}

// rawCredentials reads JSON nulls as absent.
type rawCredentials struct {
	ClientID       *string `json:"clientId"`
	Secret         *string `json:"secret"`
	TokenURL       *string `json:"tokenUrl"`
	Audience       *string `json:"audience"`
	SocketURL      *string `json:"socketUrl"`
	RegisteredWith *string `json:"registeredWith"`
}

func s(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ParseCredentials reads a client from JSON. registeredWith, when not empty,
// replaces the stored hash (a fresh registration's). Java: ClientCredentials.fromJson.
func ParseCredentials(data []byte, registeredWith string) (Credentials, error) {
	var r rawCredentials
	if err := json.Unmarshal(data, &r); err != nil {
		return Credentials{}, err
	}
	c := Credentials{ClientID: s(r.ClientID), Secret: s(r.Secret), TokenURL: s(r.TokenURL),
		Audience: s(r.Audience), SocketURL: s(r.SocketURL), RegisteredWith: s(r.RegisteredWith)}
	if registeredWith != "" {
		c.RegisteredWith = registeredWith
	}
	return c, c.validate()
}

func (c Credentials) validate() error {
	for _, f := range []struct{ name, value string }{
		{"clientId", c.ClientID}, {"secret", c.Secret}, {"tokenUrl", c.TokenURL}, {"socketUrl", c.SocketURL},
	} {
		if strings.TrimSpace(f.value) == "" {
			return fmt.Errorf("the client carries no %s", f.name)
		}
	}
	if err := scheme("tokenUrl", c.TokenURL, "http", "https"); err != nil {
		return err
	}
	return scheme("socketUrl", c.SocketURL, "ws", "wss", "http", "https")
}

func scheme(field, value string, allowed ...string) error {
	u, err := url.Parse(value)
	if err != nil {
		return fmt.Errorf("%s is not a url: '%s'", field, value)
	}
	sc := strings.ToLower(u.Scheme)
	for _, a := range allowed {
		if a == sc && u.Hostname() != "" {
			return nil
		}
	}
	return fmt.Errorf("%s is not a usable url: '%s'", field, value)
}

// JSON is the client as client.json holds it, pretty-printed as Vert.x does.
func (c Credentials) JSON() []byte {
	q := func(v string) string { b, _ := json.Marshal(v); return string(b) }
	return []byte("{\n" +
		"  \"clientId\" : " + q(c.ClientID) + ",\n" +
		"  \"secret\" : " + q(c.Secret) + ",\n" +
		"  \"tokenUrl\" : " + q(c.TokenURL) + ",\n" +
		"  \"audience\" : " + nullable(c.Audience) + ",\n" +
		"  \"socketUrl\" : " + q(c.SocketURL) + ",\n" +
		"  \"registeredWith\" : " + q(c.RegisteredWith) + "\n}")
}

func nullable(v string) string {
	if v == "" {
		return "null"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// TokenHash is the SHA-256 hex of a registration token.
func TokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// WebsocketURL is the socket url with http(s) spelled ws(s).
func WebsocketURL(socketURL string) string {
	lower := strings.ToLower(socketURL)
	switch {
	case strings.HasPrefix(lower, "https://"):
		return "wss://" + socketURL[len("https://"):]
	case strings.HasPrefix(lower, "http://"):
		return "ws://" + socketURL[len("http://"):]
	}
	return socketURL
}
