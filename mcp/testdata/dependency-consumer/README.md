# Standalone dependency consumer regression

This fixture exercises the actual registered in-process MCP CI preview tools
from a clean downstream module, together with the released Genkit and YAML v4
versions that exposed the previous writer-linter dependency leak.

Run from the Workflow repository root using a fresh temporary directory.
Independently verify the signed public Workflow commit before running.
Set `WORKFLOW_REF` to its release tag or full commit hash, `WORKFLOW_VERSION`
to its exact resolved module version, and `WORKFLOW_COMMIT` to the full
verified Git commit hash. A temporary test-only version must not become a
production dependency.

```sh
set -eu
: "${WORKFLOW_REF:?reviewed release tag or full commit required}"
: "${WORKFLOW_VERSION:?exact resolved module version required}"
: "${WORKFLOW_COMMIT:?verified full commit hash required}"
fixture="$(mktemp -d)"
cp mcp/testdata/dependency-consumer/consumer_test.go "$fixture/"
(
  cd "$fixture"
  export GOWORK=off
  go mod init example.org/workflow-mcp-consumer
  go get "github.com/GoCodeAlone/workflow@$WORKFLOW_REF" \
    github.com/firebase/genkit/go@v1.15.0 go.yaml.in/yaml/v4@v4.0.0
  go mod tidy
  # No replacement directives in the new main module.
  go list -m -f '{{if .Replace}}{{.Path}}{{end}}' all > module-replacements.txt
  if grep -q '[^[:space:]]' module-replacements.txt; then
    echo 'unexpected replacement in downstream module graph' >&2
    exit 1
  fi
  test "$(go list -m -f '{{.Version}}' github.com/GoCodeAlone/workflow)" = "$WORKFLOW_VERSION"
  test "$(go list -m -f '{{.Version}}' github.com/firebase/genkit/go)" = v1.15.0
  test "$(go list -m -f '{{.Version}}' go.yaml.in/yaml/v4)" = v4.0.0
  # Retain independent provenance/checksum evidence for the exact selected module.
  go mod download -json "github.com/GoCodeAlone/workflow@$WORKFLOW_VERSION" > workflow-origin.json
  grep -F "\"Hash\": \"$WORKFLOW_COMMIT\"" workflow-origin.json
  go list -mod=readonly -deps -test . > dependencies.txt
  if grep -Eq '^github.com/(GoCodeAlone/workflow/cigen|rhysd/actionlint(/.*)?)$' dependencies.txt; then
    echo 'writer linter leaked into MCP preview' >&2
    exit 1
  fi
  go vet -mod=readonly .
  go test -mod=readonly -race -count=1 .
)
# Retain the dependency graph, module origin/checksums, and test results.
# Remove only the freshly created fixture after recording the result.
```

If module-origin evidence is absent or differs from the reviewed commit, this
qualification is incomplete even if the preview passes. A successful preview
test does not qualify the writer's linting behavior. Run the full Workflow
`cigen/...`, MCP, and wfctl CI validation tests separately.
