package main

// Provisioning through ate-api with the gateway's own ServiceAccount token (principal
// system:serviceaccount:slipway-<team>:workspace-gateway, a global owner through the global AccessPolicy that
// `just platform-teams` writes), and browser pairing through the workspace's
// pairing endpoint (images/base/rootfs/usr/local/bin/workspace-pairing) on actor port 8081, via atenet-router.
// The idle controller (idle.go) uses the same client and endpoint to suspend, resume and probe workspaces.

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"sigs.k8s.io/yaml"
)

type provisioner interface {
	// Provision creates atespace, template, actor and egress policy as needed and resumes the actor until it runs.
	// The template combines persona and orchestrator. Only explicit grants add egress rules.
	Provision(ctx context.Context, ref actorRef, persona string, opts egressOptions) error
	// EgressPolicy replaces the actor's egress policy with egressPolicy's. Running actors use it from their next
	// connection. An actor that doesn't exist (yet) is left alone: Provision gives it the policy.
	EgressPolicy(ctx context.Context, ref actorRef, persona string, opts egressOptions) error
	// GitIdentity sets git's global user.name/user.email in the workspace.
	GitIdentity(ctx context.Context, ref actorRef, name, email string) error
	// HostLabel sets what the workspace shows as its host (shell prompt, Quark's environment name) and the GitHub login
	// its login banner reports ("" when not connected).
	HostLabel(ctx context.Context, ref actorRef, label, github string) error
	// AuthorizedKeys atomically replaces ~/.ssh/authorized_keys in the workspace via workspace-pairing.
	AuthorizedKeys(ctx context.Context, ref actorRef, keys []string) error
	// T3Pair issues a short-lived one-time T3 Code browser pairing token via workspace-pairing.
	T3Pair(ctx context.Context, ref actorRef) (string, error)
	Assignment(ctx context.Context, ref actorRef) (pod, node string)
	// Delete removes the actor and its egress policy (an extra workspace, extra.go); gone already is fine.
	Delete(ctx context.Context, ref actorRef) error
}

type ateProvisioner struct {
	addr, serverName string // api.ate-system.svc:443, api.ate-system.svc
	caFile           string // servicedns ClusterTrustBundle (same signer as the router's serving cert)
	tokenFile        string // projected ServiceAccount token, audience api.ate-system.svc
	templateDir      string // holds template-<persona>.yaml (protojson as YAML)
	egressFile       string // egress-policy.yaml; the Bedrock and Kiro rules beside it (egressPolicy)
	pairPort         int
	pair             *http.Client // DialContext through atenet-router
	pollEvery        time.Duration
	control          func() (ateapi.ControlClient, func(), error) // tests; nil: dial ate-api
}

// Substrate gives each actor a single egress policy named "default".
const actorEgressPolicyName = "default"

// bearerFile re-reads the projected token on every call: kubelet rotates it in place.
type bearerFile string

func (f bearerFile) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	b, err := os.ReadFile(string(f))
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + strings.TrimSpace(string(b))}, nil
}

func (bearerFile) RequireTransportSecurity() bool { return true }

// client dials per operation (they are rare), so a rotated trust bundle is always picked up.
func (p *ateProvisioner) client() (ateapi.ControlClient, func(), error) {
	if p.control != nil {
		return p.control()
	}
	ca, err := os.ReadFile(p.caFile)
	if err != nil {
		return nil, nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, nil, errors.New("ate-api CA bundle has no certificates")
	}
	cc, err := grpc.NewClient(p.addr,
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{ServerName: p.serverName, RootCAs: pool, MinVersion: tls.VersionTLS13})),
		grpc.WithPerRPCCredentials(bearerFile(p.tokenFile)))
	if err != nil {
		return nil, nil, err
	}
	return ateapi.NewControlClient(cc), func() { _ = cc.Close() }, nil
}

// loadProto parses a protojson YAML file the way kubectl-ate -f does.
func loadProto[T any, P interface {
	*T
	proto.Message
}](path string) (P, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path is a workspace manifest inside the mounted configmap dir
	if err != nil {
		return nil, err
	}
	j, err := yaml.YAMLToJSON(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var v T
	if err := protojson.Unmarshal(j, P(&v)); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &v, nil
}

func ignoreExists(err error) error {
	if status.Code(err) == codes.AlreadyExists {
		return nil
	}
	return err
}

// egressOptions are the per-user parts of an actor's egress policy.
type egressOptions struct {
	workspaceConfig
	// KiroAPIKey: the user saved a Kiro API key (kiro.go), so Kiro's hosts get it at egress.
	KiroAPIKey bool
	// OpenRouterAPIKey: the user saved an OpenRouter API key (openrouter.go), so OpenRouter's hosts get it at egress.
	OpenRouterAPIKey bool
	// AnthropicAPIKey: the user saved an Anthropic API key (anthropic.go), so api.anthropic.com gets it at egress.
	AnthropicAPIKey bool
	// OpenAIAPIKey: the user saved an OpenAI API key (openai.go), so api.openai.com gets it at egress.
	OpenAIAPIKey bool
}

// kiroRulesFile holds the Kiro API key rules, beside egress-policy.yaml.
const kiroRulesFile = "egress-rules-kiro-api-key.yaml"

// openrouterRulesFile holds the OpenRouter API key rules, beside egress-policy.yaml.
const openrouterRulesFile = "egress-rules-openrouter.yaml"

// anthropicRulesFile holds the Anthropic API key rules, beside egress-policy.yaml.
const anthropicRulesFile = "egress-rules-anthropic.yaml"

// openaiRulesFile holds the OpenAI API key rules, beside egress-policy.yaml.
const openaiRulesFile = "egress-rules-openai.yaml"

// egressPolicy is an actor's egress policy, built from three rule sets, in this order:
//   - egress-policy.yaml, everyone's: open passthrough, plus GitHub and Bob credentials.
//   - egress-rules-bedrock.yaml only for an explicit Bedrock grant.
//   - egress-rules-kiro-api-key.yaml, only with opts.KiroAPIKey. Without a saved key these rules would overwrite a
//     `kiro-cli login` token and answer 403 to everyone else, so no saved key means no rules (the file says more).
//
// A file that is named but can't be read fails the whole policy: the actor keeps the policy it has.
func (p *ateProvisioner) egressPolicy(ref actorRef, persona string, opts egressOptions) (*ateapi.EgressPolicy, error) {
	if persona == "" {
		persona = defaultPersona
	}
	if !personaName.MatchString(persona) { // it becomes a file name
		return nil, fmt.Errorf("bad persona %q", persona)
	}
	pol, err := loadProto[ateapi.EgressPolicy](p.egressFile)
	if err != nil {
		return nil, err
	}
	if opts.Bedrock {
		extra, err := loadProto[ateapi.EgressPolicy](filepath.Join(filepath.Dir(p.egressFile), "egress-rules-bedrock.yaml"))
		if err != nil {
			return nil, err
		}
		pol.Rules = append(pol.Rules, extra.Rules...)
	}
	if opts.KiroAPIKey {
		kiro, err := loadProto[ateapi.EgressPolicy](filepath.Join(filepath.Dir(p.egressFile), kiroRulesFile))
		if err != nil {
			return nil, err
		}
		pol.Rules = append(pol.Rules, kiro.Rules...)
	}
	if opts.OpenRouterAPIKey {
		openrouter, err := loadProto[ateapi.EgressPolicy](filepath.Join(filepath.Dir(p.egressFile), openrouterRulesFile))
		if err != nil {
			return nil, err
		}
		pol.Rules = append(pol.Rules, openrouter.Rules...)
	}
	if opts.AnthropicAPIKey {
		anthropic, err := loadProto[ateapi.EgressPolicy](filepath.Join(filepath.Dir(p.egressFile), anthropicRulesFile))
		if err != nil {
			return nil, err
		}
		pol.Rules = append(pol.Rules, anthropic.Rules...)
	}
	if opts.OpenAIAPIKey {
		openai, err := loadProto[ateapi.EgressPolicy](filepath.Join(filepath.Dir(p.egressFile), openaiRulesFile))
		if err != nil {
			return nil, err
		}
		pol.Rules = append(pol.Rules, openai.Rules...)
	}
	pol.Metadata = &ateapi.ResourceMetadata{Atespace: ref.atespace, Name: actorEgressPolicyName}
	return pol, nil
}

// putEgressPolicy creates the actor's egress policy, or replaces the one it has. Update needs the current uid and
// version, so a concurrent change makes it fail with Aborted or FailedPrecondition; it tries again then.
func putEgressPolicy(ctx context.Context, c ateapi.ControlClient, obj *ateapi.ObjectRef, pol *ateapi.EgressPolicy) error {
	var err error
	for range 3 {
		var cur *ateapi.EgressPolicy
		cur, err = c.GetActorEgressPolicy(ctx, &ateapi.GetActorEgressPolicyRequest{Actor: obj, Name: actorEgressPolicyName})
		switch {
		case status.Code(err) == codes.NotFound:
			_, err = c.CreateActorEgressPolicy(ctx, &ateapi.CreateActorEgressPolicyRequest{Actor: obj, EgressPolicy: pol})
			if status.Code(err) == codes.AlreadyExists {
				continue // created meanwhile: replace that one
			}
			return err
		case err != nil:
			return err
		}
		next := proto.Clone(pol).(*ateapi.EgressPolicy)
		next.Metadata = cur.GetMetadata() // uid and version are the update's preconditions
		_, err = c.UpdateActorEgressPolicy(ctx, &ateapi.UpdateActorEgressPolicyRequest{Actor: obj, EgressPolicy: next})
		if c := status.Code(err); c != codes.Aborted && c != codes.FailedPrecondition {
			return err
		}
	}
	return err
}

func (p *ateProvisioner) EgressPolicy(ctx context.Context, ref actorRef, persona string, opts egressOptions) error {
	c, done, err := p.client()
	if err != nil {
		return err
	}
	defer done()
	obj := &ateapi.ObjectRef{Atespace: ref.atespace, Name: ref.name}
	_, err = c.GetActor(ctx, &ateapi.GetActorRequest{Actor: obj})
	if status.Code(err) == codes.NotFound {
		return nil
	} else if err != nil {
		return fmt.Errorf("get actor: %w", err)
	}
	pol, err := p.egressPolicy(ref, persona, opts)
	if err != nil {
		return err
	}
	if err := putEgressPolicy(ctx, c, obj, pol); err != nil {
		return fmt.Errorf("egress policy: %w", err)
	}
	return nil
}

func (p *ateProvisioner) Provision(ctx context.Context, ref actorRef, persona string, opts egressOptions) error {
	if persona == "" {
		persona = defaultPersona
	}
	pol, err := p.egressPolicy(ref, persona, opts)
	if err != nil {
		return err
	}
	tmpl, err := p.actorTemplate(persona, opts.workspaceConfig)
	if err != nil {
		return err
	}
	tmpl.Metadata.Atespace = ref.atespace
	c, done, err := p.client()
	if err != nil {
		return err
	}
	defer done()
	obj := &ateapi.ObjectRef{Atespace: ref.atespace, Name: ref.name}
	if _, err := c.CreateAtespace(ctx, &ateapi.CreateAtespaceRequest{Atespace: &ateapi.Atespace{
		Metadata: &ateapi.ResourceMetadata{Name: ref.atespace}}}); ignoreExists(err) != nil {
		return fmt.Errorf("create atespace: %w", err)
	}
	if _, err := c.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: tmpl}); ignoreExists(err) != nil {
		return fmt.Errorf("create actor template: %w", err)
	}
	if _, err := c.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
		Metadata:      &ateapi.ResourceMetadata{Atespace: ref.atespace, Name: ref.name},
		ActorTemplate: &ateapi.ObjectRef{Atespace: ref.atespace, Name: tmpl.GetMetadata().GetName()},
	}}); ignoreExists(err) != nil {
		return fmt.Errorf("create actor: %w", err)
	}
	// Before the first resume, so the actor never runs without its policy. A retry replaces an existing one, so it
	// matches the user's settings now.
	if err := putEgressPolicy(ctx, c, obj, pol); err != nil {
		return fmt.Errorf("egress policy: %w", err)
	}
	for resumed := false; ; {
		a, err := c.GetActor(ctx, &ateapi.GetActorRequest{Actor: obj})
		if err != nil {
			return fmt.Errorf("get actor: %w", err)
		}
		switch st := a.GetStatus().GetState(); st {
		case ateapi.ActorState_ACTOR_STATE_RUNNING:
			return nil
		case ateapi.ActorState_ACTOR_STATE_SUSPENDED, ateapi.ActorState_ACTOR_STATE_UNSPECIFIED:
			if !resumed {
				if _, err := c.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: obj}); err != nil && status.Code(err) != codes.Aborted {
					return fmt.Errorf("resume actor: %w", err)
				}
				resumed = true
			}
		case ateapi.ActorState_ACTOR_STATE_CRASHED:
			if resumed { // crashed again after our resume: don't loop
				return fmt.Errorf("actor is %s", st)
			}
			if _, err := c.RevertActor(ctx, &ateapi.RevertActorRequest{Actor: obj}); err != nil {
				return fmt.Errorf("revert crashed actor: %w", err)
			}
			continue // SUSPENDED now: the next GetActor takes the resume branch
		case ateapi.ActorState_ACTOR_STATE_DELETING:
			return fmt.Errorf("actor is %s", st)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the actor to run: %w", ctx.Err())
		case <-time.After(p.pollEvery):
		}
	}
}

// workspaceUpgrader moves a workspace to its persona's current template: a user's own update from the dashboard
// (dashboard.go). nil on the gateway: no self-service updates.
type workspaceUpgrader interface {
	// Upgrade repoints the actor at template-<persona>.yaml's template. step reports progress for the updating page.
	Upgrade(ctx context.Context, ref actorRef, persona string, opts egressOptions, step func(string)) error
}

// Upgrade does for one actor what `workspace-gateway migrate` does for all of them: the egress policy (it may
// differ between template versions; running actors use it from their next connection), a synchronous suspend of a
// running actor (its snapshot is in S3 when it returns) or a revert of a crashed one, the template in the actor's
// atespace, then the repoint, which Substrate allows only while the actor is SUSPENDED. The actor stays suspended and
// cold-boots on next use; /home/dev (a durableDir) is kept. An actor already on the template is left alone.
func (p *ateProvisioner) Upgrade(ctx context.Context, ref actorRef, persona string, opts egressOptions, step func(string)) error {
	pol, err := p.egressPolicy(ref, persona, opts)
	if err != nil {
		return err
	}
	tmpl, err := p.actorTemplate(persona, opts.workspaceConfig)
	if err != nil {
		return err
	}
	tmpl.Metadata.Atespace = ref.atespace
	target := tmpl.GetMetadata().GetName()
	c, done, err := p.client()
	if err != nil {
		return err
	}
	defer done()
	obj := &ateapi.ObjectRef{Atespace: ref.atespace, Name: ref.name}
	a, err := c.GetActor(ctx, &ateapi.GetActorRequest{Actor: obj})
	if err != nil {
		return fmt.Errorf("get actor: %w", err)
	}
	if a.GetActorTemplate().GetName() == target {
		return nil
	}
	if err := putEgressPolicy(ctx, c, obj, pol); err != nil {
		return fmt.Errorf("egress policy: %w", err)
	}
	switch st := a.GetStatus().GetState(); st {
	case ateapi.ActorState_ACTOR_STATE_RUNNING:
		step("Saving a snapshot of your workspace")
		if _, err := c.SuspendActor(ctx, &ateapi.SuspendActorRequest{Actor: obj,
			Options: &ateapi.SuspendOptions{Mode: ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS}}); err != nil {
			return fmt.Errorf("suspend actor: %w", err)
		}
	case ateapi.ActorState_ACTOR_STATE_CRASHED: // back to SUSPENDED at its last durable snapshot
		if _, err := c.RevertActor(ctx, &ateapi.RevertActorRequest{Actor: obj}); err != nil {
			return fmt.Errorf("revert crashed actor: %w", err)
		}
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED, ateapi.ActorState_ACTOR_STATE_SUSPENDING:
	default: // resuming, deleting, ...: not something to repoint now
		return fmt.Errorf("actor is %s; try again in a minute", st)
	}
	step("Switching to the new image")
	if _, err := c.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: tmpl}); ignoreExists(err) != nil {
		return fmt.Errorf("create actor template: %w", err)
	}
	for { // a synchronous suspend has returned, but the state may still read SUSPENDING for a moment
		if a, err = c.GetActor(ctx, &ateapi.GetActorRequest{Actor: obj}); err != nil {
			return fmt.Errorf("get actor: %w", err)
		}
		st := a.GetStatus().GetState()
		if st == ateapi.ActorState_ACTOR_STATE_SUSPENDED {
			break
		}
		if st != ateapi.ActorState_ACTOR_STATE_SUSPENDING { // something resumed it meanwhile
			return fmt.Errorf("actor is %s, not suspended; try again", st)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the suspend: %w", ctx.Err())
		case <-time.After(p.pollEvery):
		}
	}
	next := proto.Clone(a).(*ateapi.Actor) // metadata uid and version are the update's preconditions
	next.Status = nil
	next.ActorTemplate = &ateapi.ObjectRef{Atespace: ref.atespace, Name: target}
	if _, err := c.UpdateActor(ctx, &ateapi.UpdateActorRequest{Actor: next}); err != nil {
		return fmt.Errorf("repoint actor: %w", err)
	}
	return nil
}

func (p *ateProvisioner) Delete(ctx context.Context, ref actorRef) error {
	c, done, err := p.client()
	if err != nil {
		return err
	}
	defer done()
	obj := &ateapi.ObjectRef{Atespace: ref.atespace, Name: ref.name}
	if _, err := c.DeleteActorEgressPolicy(ctx, &ateapi.DeleteActorEgressPolicyRequest{Actor: obj, Name: actorEgressPolicyName}); ignoreNotFound(err) != nil {
		return fmt.Errorf("delete egress policy: %w", err)
	}
	if _, err := c.DeleteActor(ctx, &ateapi.DeleteActorRequest{Actor: obj}); ignoreNotFound(err) != nil {
		return fmt.Errorf("delete actor: %w", err)
	}
	return nil
}

func ignoreNotFound(err error) error {
	if status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}

// Revert discards a crashed actor's lost execution and leaves it SUSPENDED on its durable snapshot.
func (p *ateProvisioner) Revert(ctx context.Context, atespace, actor string) error {
	c, done, err := p.client()
	if err != nil {
		return err
	}
	defer done()
	_, err = c.RevertActor(ctx, &ateapi.RevertActorRequest{Actor: &ateapi.ObjectRef{Atespace: atespace, Name: actor}})
	return err
}

func (p *ateProvisioner) Assignment(ctx context.Context, ref actorRef) (string, string) {
	c, done, err := p.client()
	if err != nil {
		return "", ""
	}
	defer done()
	a, err := c.GetActor(ctx, &ateapi.GetActorRequest{Actor: &ateapi.ObjectRef{Atespace: ref.atespace, Name: ref.name}})
	if err != nil {
		return "", ""
	}
	w := a.GetStatus().GetWorkerAssignment()
	if w == nil {
		return "", ""
	}
	return w.GetWorkerNamespace() + "/" + w.GetWorkerPod(), w.GetNodeName()
}

// Actor reads the actor from ate-api (admin.go).
func (p *ateProvisioner) Actor(ctx context.Context, ref actorRef) (*ateapi.Actor, error) {
	c, done, err := p.client()
	if err != nil {
		return nil, err
	}
	defer done()
	return c.GetActor(ctx, &ateapi.GetActorRequest{Actor: &ateapi.ObjectRef{Atespace: ref.atespace, Name: ref.name}})
}

// ActorState is the actor's Substrate state (idle.go).
func (p *ateProvisioner) ActorState(ctx context.Context, ref actorRef) (ateapi.ActorState, error) {
	c, done, err := p.client()
	if err != nil {
		return 0, err
	}
	defer done()
	a, err := c.GetActor(ctx, &ateapi.GetActorRequest{Actor: &ateapi.ObjectRef{Atespace: ref.atespace, Name: ref.name}})
	return a.GetStatus().GetState(), err
}

// Suspend is a synchronous suspend: it returns once the snapshot is in S3, so a lost node can't take it along.
func (p *ateProvisioner) Suspend(ctx context.Context, ref actorRef) error {
	c, done, err := p.client()
	if err != nil {
		return err
	}
	defer done()
	_, err = c.SuspendActor(ctx, &ateapi.SuspendActorRequest{Actor: &ateapi.ObjectRef{Atespace: ref.atespace, Name: ref.name},
		Options: &ateapi.SuspendOptions{Mode: ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS}})
	return err
}

// Resume starts a suspended actor; ABORTED (someone else is resuming it) counts as done.
func (p *ateProvisioner) Resume(ctx context.Context, ref actorRef) error {
	c, done, err := p.client()
	if err != nil {
		return err
	}
	defer done()
	_, err = c.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: &ateapi.ObjectRef{Atespace: ref.atespace, Name: ref.name}})
	if status.Code(err) == codes.Aborted {
		return nil
	}
	return err
}

// Activity reads what Quark is doing from the workspace endpoint (GET /activity). Call it only for a RUNNING actor:
// through the router, a request to a suspended one resumes it. Older images answer 404, which is an error here.
func (p *ateProvisioner) Activity(ctx context.Context, ref actorRef) (quarkActivity, error) {
	var a quarkActivity
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+upstreamHost(ref.atespace, ref.name, p.pairPort)+"/activity", nil)
	if err != nil {
		return a, err
	}
	resp, err := p.pair.Do(req)
	if err != nil {
		return a, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return a, fmt.Errorf("activity endpoint: HTTP %d", resp.StatusCode)
	}
	return a, json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&a)
}

// Eviction is when the workspace's PID1 last got SIGTERM (GET /eviction; idle.go). RUNNING actors only, like Activity.
// Images without the endpoint (0.3.0 and older) answer 404, which is no SIGTERM: their PID1 exits on one anyway.
func (p *ateProvisioner) Eviction(ctx context.Context, ref actorRef) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+upstreamHost(ref.atespace, ref.name, p.pairPort)+"/eviction", nil)
	if err != nil {
		return time.Time{}, err
	}
	resp, err := p.pair.Do(req)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return time.Time{}, nil
	default:
		return time.Time{}, fmt.Errorf("eviction endpoint: HTTP %d", resp.StatusCode)
	}
	var e struct {
		SIGTERM int64 `json:"sigterm"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<10)).Decode(&e); err != nil || e.SIGTERM <= 0 {
		return time.Time{}, err
	}
	return time.Unix(e.SIGTERM, 0), nil
}

// GitIdentity posts to the workspace-pairing endpoint (port 8081), retrying across a cold boot.
func (p *ateProvisioner) GitIdentity(ctx context.Context, ref actorRef, name, email string) error {
	body, _ := json.Marshal(map[string]string{"name": name, "email": email})
	return p.post(ctx, ref, "/git-identity", body)
}

func (p *ateProvisioner) HostLabel(ctx context.Context, ref actorRef, label, github string) error {
	body, _ := json.Marshal(map[string]string{"label": label, "github": github})
	return p.post(ctx, ref, "/host-label", body)
}

func (p *ateProvisioner) AuthorizedKeys(ctx context.Context, ref actorRef, keys []string) error {
	if keys == nil {
		keys = []string{}
	}
	body, _ := json.Marshal(map[string][]string{"keys": keys})
	return p.post(ctx, ref, "/authorized-keys", body)
}

// errT3PairUnsupported means the workspace's pairing server returned 404 for /t3-pair (an image built before T3
// pairing was added). Retrying won't help; the workspace needs an updated image.
var errT3PairUnsupported = errors.New("workspace image does not support /t3-pair")

func (p *ateProvisioner) T3Pair(ctx context.Context, ref actorRef) (string, error) {
	var err error
	for i := 0; i < 3; i++ {
		var cred string
		if cred, err = p.t3PairOnce(ctx, ref); err == nil || errors.Is(err, errT3PairUnsupported) {
			return cred, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return "", err
}

func (p *ateProvisioner) t3PairOnce(ctx context.Context, ref actorRef) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+upstreamHost(ref.atespace, ref.name, p.pairPort)+"/t3-pair", nil)
	if err != nil {
		return "", err
	}
	resp, err := p.pair.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("workspace endpoint /t3-pair: HTTP 404: %w", errT3PairUnsupported)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("workspace endpoint /t3-pair: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Credential string `json:"credential"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&out); err != nil {
		return "", err
	}
	if out.Credential == "" {
		return "", fmt.Errorf("workspace endpoint /t3-pair: empty credential")
	}
	return out.Credential, nil
}

// post sends body to path on the workspace endpoint, expecting 204, with cold-boot retries.
func (p *ateProvisioner) post(ctx context.Context, ref actorRef, path string, body []byte) error {
	var err error
	for i := 0; i < 3; i++ {
		if err = p.postOnce(ctx, ref, path, body); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return err
}

func (p *ateProvisioner) postOnce(ctx context.Context, ref actorRef, path string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+upstreamHost(ref.atespace, ref.name, p.pairPort)+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.pair.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("workspace endpoint %s: HTTP %d", path, resp.StatusCode)
	}
	return nil
}
