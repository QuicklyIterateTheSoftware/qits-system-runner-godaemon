package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// AgentAsk is the question to the nodes' control service (POST /nodes/api/nodes/{target}/agent-update).
type AgentAsk struct {
	Platform     string        `json:"platform"`
	Installed    string        `json:"installed"`
	PlatformHost bool          `json:"platformHost"`
	Failed       *AgentFailure `json:"failed"`
}

// AgentFailure is the offer that this runner could not carry out.
type AgentFailure struct {
	OfferedAt time.Time `json:"offeredAt"`
	Reason    string    `json:"reason"`
}

// AgentAnswer is what to do: State is current, wait or install.
type AgentAnswer struct {
	State        string     `json:"state"`
	Version      string     `json:"version"`
	Build        string     `json:"build"`
	SHA256       string     `json:"sha256"`
	OfferedAt    *time.Time `json:"offeredAt"`
	ExpectReport bool       `json:"expectReport"`
	Confirmed    bool       `json:"confirmed"`
	Reason       string     `json:"reason"`
}

// errNotANode is of a target that has not joined the network of the nodes, as far as the control service knows.
var errNotANode = errors.New("this target is no node there")

// AgentService is the control service of the nodes; the seam a test scripts.
type AgentService interface {
	Ask(ctx context.Context, target string, ask AgentAsk) (AgentAnswer, error)
	// Program is the newest agent for platform.
	Program(ctx context.Context, platform string) ([]byte, error)
}

// NodesURL is the control service of the nodes, at the host of the project nodes:
// https://system.qits.example.eu -> https://nodes.example.eu. "" where NetworkAccessURL is.
func NodesURL(hostURL string) string {
	base := ApplicationURL(hostURL, "nodes")
	if base == "" {
		return ""
	}
	u, err := url.Parse(base) // https://nodes.qits.example.eu/nodes
	if err != nil {
		return ""
	}
	labels := strings.Split(u.Host, ".")
	return "https://nodes." + strings.Join(labels[2:], ".")
}

// HTTPAgentService asks the control service at Base. The bearer goes there only, over https, and not with the download,
// which is open.
type HTTPAgentService struct {
	Base   string
	Bearer Bearer
	client *http.Client
}

// NewHTTPAgentService is the production service: no redirects, bounded in time and size.
func NewHTTPAgentService(base string, bearer Bearer) *HTTPAgentService {
	return &HTTPAgentService{Base: base, Bearer: bearer, client: &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

const maxAgent = 64 << 20

func (s *HTTPAgentService) do(ctx context.Context, limit time.Duration, method, path string, body []byte, bearer string, most int64) (int, []byte, error) {
	if !strings.HasPrefix(s.Base, "https://") {
		return 0, nil, errors.New("refuses to ask a non-https URL")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, s.Base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, most+1))
	if err == nil && int64(len(raw)) > most {
		err = fmt.Errorf("an answer of more than %d bytes", most)
	}
	return resp.StatusCode, raw, err
}

// Ask is one question.
func (s *HTTPAgentService) Ask(ctx context.Context, target string, ask AgentAsk) (out AgentAnswer, err error) {
	bctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	token, err := s.Bearer(bctx)
	cancel()
	if err != nil {
		return out, fmt.Errorf("no bearer: %w", err)
	}
	body, err := json.Marshal(ask)
	if err != nil {
		return out, err
	}
	status, raw, err := s.do(ctx, 15*time.Second, http.MethodPost, "/nodes/api/nodes/"+url.PathEscape(target)+"/agent-update", body, token, 64<<10)
	switch {
	case err != nil:
		return out, err
	case status == http.StatusNotFound:
		var problem struct{ Code string }
		if json.Unmarshal(raw, &problem) == nil && problem.Code == "unknown-node" {
			return out, errNotANode
		}
		return out, errors.New("it answered 404")
	case status != http.StatusOK:
		return out, fmt.Errorf("it answered %d", status)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, errors.New("its answer is not the JSON expected")
	}
	if out.State == "install" && (!sha256Hex.MatchString(out.SHA256) || !sha256Hex.MatchString(out.Build) || out.OfferedAt == nil) {
		return out, errors.New("its offer names no program")
	}
	return out, nil
}

// Program downloads the agent.
func (s *HTTPAgentService) Program(ctx context.Context, platform string) ([]byte, error) {
	status, raw, err := s.do(ctx, 5*time.Minute, http.MethodGet, "/join/nodes-agent/"+platform, nil, "", maxAgent)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("it answered %d", status)
	}
	return raw, err
}
