// Package instrument is the shared core of agent-driven instrumentation:
// bronto setup app, compose and cluster. It detects what a target is made
// of, plans how to make it send telemetry to Bronto, and (later) applies
// that plan. The Plan is the contract an external coding agent consumes;
// SCHEMA.md in this directory documents it.
//
// The package does no I/O against Bronto. Detection reads local files (and,
// for clusters, runs kubectl read-only through a Kubectl func), planning is
// pure, and the renderers turn a Baseline into compose or Helm YAML.
package instrument

import (
	"context"
	"errors"

	"github.com/bronto-community/bronto-cli/internal/instrument/canitrace"
)

// SchemaVersion names the Plan JSON shape. Bump it on any breaking change
// (a renamed or removed field, a changed meaning); adding a field is not
// breaking.
const SchemaVersion = "bronto.instrument.plan/v1alpha1"

// TargetKind is what is being instrumented.
type TargetKind string

const (
	KindApp     TargetKind = "app"     // a repository or directory with application code
	KindCompose TargetKind = "compose" // a Docker Compose file
	KindCluster TargetKind = "cluster" // a live Kubernetes cluster, by kubeconfig context
)

// Tier is how deep the instrumentation goes.
type Tier string

const (
	// TierAuto lets the planner pick: full for agent and LLM code it can
	// see, baseline for the rest.
	TierAuto Tier = "auto"
	// TierBaseline is zero-code: OBI (eBPF) with GenAI capture plus an
	// OpenTelemetry Collector. Every LLM, tool and MCP call over HTTP, with
	// tokens, but no agent-loop spans.
	TierBaseline Tier = "baseline"
	// TierFull is code instrumentation by a coding agent following a
	// framework playbook: agent loop, LLM calls and tool calls as one trace.
	TierFull Tier = "full"
)

// ParseTier accepts auto, baseline or full.
func ParseTier(s string) (Tier, error) {
	switch t := Tier(s); t {
	case TierAuto, TierBaseline, TierFull:
		return t, nil
	}
	return "", errors.New("tier must be auto, baseline or full")
}

// Target is what a command was pointed at.
type Target struct {
	Kind TargetKind `json:"kind"`
	// Location is a directory, a compose file, owner/repo for a remote
	// repository, or a kubeconfig context ("" is the current context).
	Location string `json:"location"`
	// Remote is set for owner/repo targets: the changes go to a pull request.
	Remote bool `json:"remote,omitempty"`
}

// Component is one thing detection recognised: a framework, an LLM client,
// an existing OpenTelemetry setup.
type Component struct {
	Name     string `json:"name"`     // canonical name, e.g. pydantic-ai, openai, opentelemetry-sdk
	Category string `json:"category"` // agent-framework, llm-client, otel, otel-collector, obi
	Language string `json:"language,omitempty"`
	Evidence string `json:"evidence"` // the file (relative to the target) that showed it
	// Playbook names the playbook in internal/instrument/playbooks that
	// covers it, when there is one.
	Playbook string `json:"playbook,omitempty"`
	// Packages are the manifest dependency names that showed it, as
	// detection normalised them, for looking up canitrace recipes. Not in
	// the plan JSON: a step that found a recipe says so in its recipe.
	Packages []string `json:"-"`
}

// Service is a runnable unit inside the target: a compose service or a
// Kubernetes workload.
type Service struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"` // Kubernetes namespace
	Kind      string `json:"kind,omitempty"`      // Deployment, StatefulSet, DaemonSet; empty for compose
	Image     string `json:"image,omitempty"`
	Build     string `json:"build,omitempty"` // compose build context, relative to the compose file
	// ContainerName is a compose service's explicit container_name.
	ContainerName string `json:"container_name,omitempty"`
	Ports         []int  `json:"ports,omitempty"` // container ports
	// NetworkMode and Networks are a compose service's network_mode and
	// networks (names), when set.
	NetworkMode string   `json:"network_mode,omitempty"`
	Networks    []string `json:"networks,omitempty"`
	// Profiles are a compose service's profiles: it starts only when one
	// of them is active.
	Profiles []string `json:"profiles,omitempty"`
	// OneShot: a compose service another one waits for to complete
	// (depends_on condition service_completed_successfully): a migration
	// or seed job, which setup doesn't instrument or wait for.
	OneShot bool `json:"one_shot,omitempty"`
	// Components found in the service's build context or environment.
	Components []Component `json:"components,omitempty"`
}

// Detection is what a Detector found in a target.
type Detection struct {
	Target     Target      `json:"target"`
	Languages  []string    `json:"languages,omitempty"`
	Components []Component `json:"components,omitempty"`
	Services   []Service   `json:"services,omitempty"`
	// Related are other targets found inside this one, e.g. a compose file
	// or Helm chart inside an app directory.
	Related []Target `json:"related,omitempty"`
	Notes   []string `json:"notes,omitempty"`
	// Platform is a managed Kubernetes platform detection recognised
	// (cluster targets only).
	Platform *Platform `json:"platform,omitempty"`
	// Source is the target file's content as read, for planners that
	// patch it (compose). Not part of the plan JSON.
	Source []byte `json:"-"`
}

// HasCategory reports whether any component, in the target or a service,
// is in category.
func (d Detection) HasCategory(category string) bool {
	for _, c := range d.allComponents() {
		if c.Category == category {
			return true
		}
	}
	return false
}

func (d Detection) allComponents() []Component {
	out := append([]Component{}, d.Components...)
	for _, s := range d.Services {
		out = append(out, s.Components...)
	}
	return out
}

// Platform is a managed Kubernetes platform: GKE Autopilot, EKS Fargate
// or OpenShift.
type Platform struct {
	Name     string `json:"name"`     // gke-autopilot, eks-fargate, openshift
	Evidence string `json:"evidence"` // what showed it
	// Blocks: OBI's privileged DaemonSet can't run there, so setup cluster
	// stops. Without it, only some nodes are affected (a note says which).
	Blocks bool `json:"blocks"`
}

// StepKind says who carries a step out and how.
type StepKind string

const (
	// StepWriteFile writes a generated file. The CLI does it.
	StepWriteFile StepKind = "write_file"
	// StepAgentEdit is a code change a coding agent makes, following Playbook.
	StepAgentEdit StepKind = "agent_edit"
	// StepSetEnv sets environment variables where the service runs.
	StepSetEnv StepKind = "set_env"
	// StepRun is a command to run (deploy, smoke run). Shown, never run by plan.
	StepRun StepKind = "run"
	// StepVerify runs bronto setup verify.
	StepVerify StepKind = "verify"
)

// Step is one action of a plan, in order.
type Step struct {
	ID      string   `json:"id"`
	Kind    StepKind `json:"kind"`
	Tier    Tier     `json:"tier"`
	Summary string   `json:"summary"`
	// Service the step is about, when it is about one.
	Service  string   `json:"service,omitempty"`
	Playbook string   `json:"playbook,omitempty"`
	Files    []string `json:"files,omitempty"`
	Env      []EnvVar `json:"env,omitempty"`
	Command  string   `json:"command,omitempty"`
	// Recipe is the canitrace recipe for what an agent_edit step
	// instruments, when the embedded canitrace data has one.
	Recipe *canitrace.Ref `json:"recipe,omitempty"`
	// Skill is the OpenTelemetry agent skill a base-instrumentation
	// agent_edit step follows (an app's language, no GenAI).
	Skill *SkillRef `json:"skill,omitempty"`
	// Automated: the CLI can carry the step out itself on apply. Steps that
	// are not automated are for the user or their coding agent.
	Automated bool `json:"automated"`
}

// SkillRef names a language skill of ollygarden/opentelemetry-agent-skills
// at the release and commit the CLI pins.
type SkillRef struct {
	Name     string `json:"name"` // otel-python, otel-js, otel-go, otel-java, otel-dotnet, otel-ruby
	Language string `json:"language"`
	Repo     string `json:"repo"`
	Version  string `json:"version"`
	Commit   string `json:"commit"`
}

// FileAction is what happens to a file.
type FileAction string

const (
	FileCreate FileAction = "create"
	FileModify FileAction = "modify"
)

// FileChange is one file a plan writes or changes. Content is set for
// generated files, so an agent or a reviewer can see exactly what lands.
type FileChange struct {
	Path    string     `json:"path"` // relative to the target's directory
	Action  FileAction `json:"action"`
	Summary string     `json:"summary"`
	Content string     `json:"content,omitempty"`
}

// SpanExpectation is a kind of span verify must find.
type SpanExpectation struct {
	Operation  string   `json:"operation"` // gen_ai.operation.name: invoke_agent, chat, execute_tool
	Min        int      `json:"min"`
	Required   bool     `json:"required"`
	Attributes []string `json:"attributes,omitempty"`
}

// VerifyExpectations is what bronto setup verify checks after apply.
type VerifyExpectations struct {
	Command string `json:"command"`
	Service string `json:"service,omitempty"`
	// Services are the service.name values this plan instruments, which
	// bronto setup waits for after applying (empty: any service). Each
	// must send spans.
	Services []string `json:"services,omitempty"`
	// GenAIServices are those of Services where detection found an agent
	// framework or LLM client: only they must also send GenAI spans (a
	// chat span, model, token usage). Empty: no GenAI checks.
	GenAIServices []string          `json:"genai_services,omitempty"`
	RunID         string            `json:"run_id,omitempty"`
	Expect        []string          `json:"expect"` // traces; genai when GenAIServices isn't empty
	Spans         []SpanExpectation `json:"spans,omitempty"`
	NoFields      []string          `json:"no_fields,omitempty"` // must be absent, e.g. message content when capture is off
}

// Plan is the contract between the CLI and whoever applies it (the CLI
// itself for automated steps, a coding agent for the rest). See SCHEMA.md.
type Plan struct {
	SchemaVersion string `json:"schema_version"`
	// RunID is set only by the hidden --run-id flag (CI and tests): it
	// tags a run so verify can tell it apart.
	RunID          string       `json:"run_id,omitempty"`
	Target         Target       `json:"target"`
	Tier           Tier         `json:"tier"`
	CaptureContent bool         `json:"capture_content"`
	PR             bool         `json:"pr"`
	Export         Export       `json:"export"`
	Detection      Detection    `json:"detection"`
	Steps          []Step       `json:"steps"`
	Files          []FileChange `json:"files"`
	// PullRequest is the pull request applying opens or updates
	// (setup cluster --pr).
	PullRequest *PullRequestPlan   `json:"pull_request,omitempty"`
	Verify      VerifyExpectations `json:"verify"`
	Warnings    []string           `json:"warnings,omitempty"`
	// Existing is the telemetry already there (existing.go), and
	// ExistingMode how this plan proceeds with it (--existing).
	Existing     []Existing   `json:"existing,omitempty"`
	ExistingMode ExistingMode `json:"existing_mode,omitempty"`
	// Key is the ingestion key the CLI provides for the target (compose,
	// cluster). The CLI sets it after planning; it never holds the secret.
	Key *KeyPlan `json:"key,omitempty"`
}

// KeySource is where a target's ingestion key comes from.
type KeySource string

const (
	KeyCreate KeySource = "create" // a new ingestion-only key, created on apply
	KeyReuse  KeySource = "reuse"  // the key an earlier setup created, already stored
	KeyKeep   KeySource = "keep"   // a key already in .env that bronto didn't create: kept
	KeyEnv    KeySource = "env"    // BRONTO_INGEST_KEY from the environment (--key-from-env): nothing created
	KeyManual KeySource = "manual" // nothing the CLI can store: a step for the user
)

// KeyPlan says how the plan provides the ingestion key.
type KeyPlan struct {
	Source KeySource `json:"source"`
	// Name is the key's name in Bronto (create, reuse).
	Name string `json:"name,omitempty"`
	// TTLSeconds is the new key's lifetime; 0 means it never expires.
	TTLSeconds int64 `json:"ttl_seconds,omitempty"`
	// Store is where the secret goes: ".env" (compose) or a Kubernetes
	// secret "bronto/bronto-ingest" (cluster).
	Store string `json:"store,omitempty"`
	// Rotate: --rotate-key. Revoke names the keys an earlier setup created
	// that are revoked once the new key is rolled out.
	Rotate bool     `json:"rotate,omitempty"`
	Revoke []string `json:"revoke,omitempty"`
	Note   string   `json:"note,omitempty"`
}

// Options are the user's choices that shape a plan.
type Options struct {
	Tier           Tier
	CaptureContent bool
	PR             bool
	// RunID, when set (the hidden --run-id flag, for CI and tests), tags
	// the verify run: the smoke run's resource attributes, and the
	// collector's env-gated run-id processor. Empty: no run-id plumbing in
	// any generated file or step.
	RunID string
	// Endpoint is the Bronto ingestion base URL for the account's region
	// (or its configured ingest_url).
	Endpoint string
	// ServiceNamespace, when set, becomes service.namespace (the log
	// collection) for every service the plan touches.
	ServiceNamespace string
	// Install: the CLI installs into the cluster itself (setup cluster
	// --apply), so the install steps are automated.
	Install bool
	// ComposeFiles are the -f files of the compose up command, run from
	// the compose file's directory; nil leaves them to docker compose (the
	// default file and its override, or COMPOSE_FILE in that directory's
	// .env), as with the user's own docker compose up.
	ComposeFiles []string
	// PRRepo (owner/repo): setup cluster --pr commits the files there
	// through the GitHub API and opens a pull request. PRPrefix is --out's
	// path in that repository ("" = its root).
	PRRepo, PRPrefix string
	// Namespaces are the Kubernetes namespaces OBI instruments (setup
	// cluster -n): every workload in them. AllNamespaces instead
	// instruments every namespace but the system ones. A cluster plan needs
	// one of them (ErrNoNamespace).
	Namespaces    []string
	AllNamespaces bool
	// SharedOBI: compose gets one OBI for every container (host PID
	// namespace, Docker socket) instead of a sidecar per service.
	SharedOBI bool
	// Existing is what is already there; ExistingMode how to proceed
	// (amend, replace, add; "" when nothing needs a decision).
	Existing     []Existing
	ExistingMode ExistingMode
	// Recipes, when not nil, attaches canitrace recipes to agent_edit
	// steps whose component a recipe covers.
	Recipes *canitrace.Catalog
}

// Detector finds what a target is made of. It only reads.
type Detector interface {
	Detect(ctx context.Context, t Target) (Detection, error)
}

// Planner turns a detection into a plan. It is pure.
type Planner interface {
	Plan(ctx context.Context, d Detection, o Options) (Plan, error)
}

// ApplyResult is what Apply did.
type ApplyResult struct {
	Written []string `json:"written,omitempty"`
	Skipped []string `json:"skipped,omitempty"` // steps left for the user or an agent
	PRURL   string   `json:"pr_url,omitempty"`
	// PRCreated: the pull request is new (else an open one was updated).
	PRCreated bool `json:"pr_created,omitempty"`
	// Branch and Commit: the change went to a new local branch (a pull
	// request not opened yet); PRDescription is the file holding its
	// description.
	Branch        string `json:"branch,omitempty"`
	Commit        string `json:"commit,omitempty"`
	PRDescription string `json:"pr_description,omitempty"`
	// Ran are the commands apply ran (secrets never appear in them).
	Ran []string `json:"ran,omitempty"`
}

// Applier carries out a plan's automated steps.
type Applier interface {
	Apply(ctx context.Context, p Plan) (ApplyResult, error)
}

// ErrNotImplemented is returned by appliers that don't exist yet.
var ErrNotImplemented = errors.New("apply is not implemented yet")

// NotImplementedApplier is the placeholder Applier until baseline apply
// lands: it writes nothing.
type NotImplementedApplier struct{}

func (NotImplementedApplier) Apply(context.Context, Plan) (ApplyResult, error) {
	return ApplyResult{}, ErrNotImplemented
}
