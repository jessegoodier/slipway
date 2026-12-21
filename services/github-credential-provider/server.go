package main

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/url"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github-credential-provider/credprovider"

	"shared/sealed"
	"shared/team"
)

// Credential paths: the ate-secret:// URIs in the chart's egress rules are https-like, with the team's host
// (team.CredentialHost) and one of these. A URI never names a user: the user always comes from the actor SPIFFE ID the
// egress gateway verified, so an actor can only ever get its own user's credentials.
const (
	pathGitBasic = "/user-token/git-basic" // github.com, policy prefix "Basic "
	pathAPI      = "/user-token/api"       // api.github.com, policy prefix "token "
)

// apiKeyPaths are the per-user API keys served, returned as saved: the policy adds the prefix. Only users who saved a
// key have its rule (workspace-gateway provision.go egressPolicy), except Bob's, which everyone has.
var apiKeyPaths = map[string]string{
	"/bob/api-key":        sealed.BobKey,
	"/kiro/api-key":       sealed.KiroKey,
	"/openrouter/api-key": sealed.OpenRouterKey,
	"/anthropic/api-key":  sealed.AnthropicKey,
	"/openai/api-key":     sealed.OpenAIKey,
}

// actorTrustDomain is Substrate's resources.ActorSPIFFETrustDomain: spiffe://substrate-actor.local/actor/<atespace>/<name>.
const actorTrustDomain = "substrate-actor.local"

type server struct {
	credprovider.UnimplementedCredentialProviderServer
	team   team.ID
	tokens accessTokens
	keys   apiKeys
}

type apiKeys interface {
	APIKey(ctx context.Context, user, kind string) (string, error) // errNoAPIKey: none saved
}

type accessTokens interface {
	Access(ctx context.Context, user string) (string, error)
}

// userFromActor maps the actor the egress gateway verified to one of this team's users. atenet-egress is shared by every
// team on the cluster and asks the provider a URI names, whoever's actor it is for, so this check is what keeps one
// team's credentials from another team's workspace.
func (s *server) userFromActor(spiffeID string) (string, error) {
	u, err := url.Parse(spiffeID)
	if err != nil || u.Scheme != "spiffe" || u.Host != actorTrustDomain {
		return "", errors.New("not an actor SPIFFE ID")
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "actor" || parts[2] == "" {
		return "", errors.New("not an actor SPIFFE ID")
	}
	user, ok := s.team.UserOf(parts[1])
	if !ok {
		return "", errors.New("actor is not in one of this team's user atespaces")
	}
	return user, nil
}

// credentialPath is the path of a URI addressed to this team's provider.
func (s *server) credentialPath(uri string) (string, bool) {
	return strings.CutPrefix(uri, "ate-secret://"+s.team.CredentialHost())
}

func (s *server) FetchSecret(ctx context.Context, req *credprovider.FetchSecretRequest) (*credprovider.FetchSecretResponse, error) {
	user, err := s.userFromActor(req.GetActorSpiffeId())
	if err != nil {
		slog.Warn("fetch denied", "actor", req.GetActorSpiffeId(), "err", err)
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	uri := req.GetUri()
	path, ours := s.credentialPath(uri)
	kind, isKey := apiKeyPaths[path]
	var tok string
	switch {
	case ours && isKey:
		tok, err = s.keys.APIKey(ctx, user, kind)
	case ours && (path == pathGitBasic || path == pathAPI):
		tok, err = s.tokens.Access(ctx, user)
	default:
		slog.Warn("fetch denied: unknown uri", "user", user, "uri", uri)
		return nil, status.Error(codes.NotFound, "unknown credential URI")
	}
	switch {
	case errors.Is(err, errNotConnected), errors.Is(err, errReauth), errors.Is(err, errNoAPIKey):
		slog.Info("fetch denied", "user", user, "uri", uri, "reason", err.Error())
		return nil, status.Error(codes.NotFound, err.Error()) // egress answers 403
	case err != nil:
		slog.Error("fetch failed", "user", user, "uri", uri, "err", err)
		return nil, status.Error(codes.Unavailable, "token unavailable") // egress answers 503 (retryable)
	}
	slog.Debug("fetch", "user", user, "uri", uri)
	if path == pathGitBasic {
		// git sends HTTP Basic; GitHub takes the user token as the password with any username.
		tok = base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	}
	return &credprovider.FetchSecretResponse{OpaqueBytes: []byte(tok)}, nil
}
