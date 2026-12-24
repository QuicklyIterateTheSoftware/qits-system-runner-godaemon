package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/contracts/foreign/nodescontrol"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/edge"
)

// The update of the node's nodes-agent (qits-5018).
func nodesControlPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, nodescontrol.FS, "nodes-control-goservice")
	round := contracts.OnSchedule("the nodes-agent round, every 5 min")
	ask := func(state, want string, consumes ...string) contracts.GoldenRow {
		return contracts.GoldenRow{
			Trigger: round, State: state, OperationID: "askAgentUpdate", Client: "internal/edge.HTTPAgentService.do",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"}, Consumes: consumes,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				var body edge.AgentAsk
				if err := json.Unmarshal(op.Body, &body); err != nil {
					return err
				}
				if v, ok := op.Params["installed"]; ok {
					body.Installed = v
				}
				got, err := edge.NewHTTPAgentService(tlsFront(t, base), bearerFor(op)).Ask(ctx, op.Params["node"], body)
				if want == "" {
					if err == nil {
						return errors.New("it took a refusal for an answer")
					}
					return nil
				}
				if err == nil && got.State != want {
					err = fmt.Errorf("want %s, got %+v", want, got)
				}
				return err
			},
		}
	}
	return gm.Pact(t, consumerName, nil,
		ask("a new release of the agent, asked by the runner of a node", "install", "state", "version", "build", "sha256", "offeredAt", "expectReport", "confirmed"),
		ask("a new release of the agent that another node installs first, asked by the runner of a node", "wait", "state", "reason"),
		ask("the newest agent, asked by the runner of a node", "current", "state", "confirmed"),
		ask("a node that was removed, asked by its runner", "", "code"),
		ask("no release of the agent, asked by the runner of a node", ""),
		contracts.GoldenRow{
			Trigger: round, State: "a release of the agent", OperationID: "getAgentProgram", Client: "internal/edge.HTTPAgentService.do",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := edge.NewHTTPAgentService(tlsFront(t, base), nil).Program(ctx, op.Params["platform"])
				return err
			},
		},
	)
}
