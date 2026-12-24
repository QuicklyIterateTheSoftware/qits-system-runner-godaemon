# nodes-control golden masters (copy)

- Committed copy of nodes-control-goservice's golden masters, project `nodes`, at commit
  `33e5615` of its branch `epic/qits-4986-runner`: the call this runner makes was not
  released when it was written (qits-5018).
- A copy because no repository of the project qits may name a module of another
  project in go.mod (qits-5163).
- nodes-control-goservice verifies this runner's published pact in its own
  release (fetch deployed pacts).
- Refresh by hand when this runner's calls to it change, from the released
  module:

      rm -rf golden-masters && cp -r "$(go mod download -json qits.wohlben.eu/nodes-control-golden-masters@<version> | jq -r .Dir)/golden-masters" . && chmod -R u+w golden-masters
