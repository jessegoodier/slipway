// bedrock-finops-proxy: Claude Code (Bedrock mode) in each user's Substrate actor calls Bedrock through this service.
// It verifies the actor JWT the egress gateway injects, enforces the per-user daily cap, re-signs with SigV4 as a
// per-user session of the invoker role (assumed from EKS Pod Identity), meters cost, tracks activity and logs prompts.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"shared/db"
	"shared/team"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		slog.Error("missing required env", "name", k)
		os.Exit(2)
	}
	return v
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	var profiles map[string]string // {"claude-sonnet-5-5": "arn:aws:bedrock:...:application-inference-profile/..."}
	if err := json.Unmarshal([]byte(mustEnv("MODEL_PROFILES")), &profiles); err != nil {
		slog.Error("bad MODEL_PROFILES", "err", err)
		os.Exit(2)
	}
	id, err := team.Parse(os.Getenv("TEAM"))
	if err != nil {
		slog.Error("bad TEAM", "err", err)
		os.Exit(2)
	}
	region := env("BEDROCK_REGION", "us-east-1")
	limit, err := strconv.ParseFloat(env("DEFAULT_DAILY_LIMIT_USD", "10"), 64)
	if err != nil || limit <= 0 {
		slog.Error("bad DEFAULT_DAILY_LIMIT_USD")
		os.Exit(2)
	}

	auth, err := newOIDCVerifier(id, env("ACTOR_JWT_ISSUER", "https://idp.ate-system.svc"),
		env("ACTOR_JWT_AUDIENCE", "bedrock-proxy"), os.Getenv("ACTOR_JWT_CA_FILE"))
	if err != nil {
		slog.Error("jwt verifier", "err", err)
		os.Exit(1)
	}
	cfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(region))
	if err != nil {
		slog.Error("aws config", "err", err)
		os.Exit(1)
	}
	bucket := os.Getenv("PROMPT_LOG_BUCKET")
	pool, err := db.Open(context.Background())
	if err != nil {
		slog.Error("database", "err", err)
		os.Exit(1)
	}
	defer pool.Close()
	p := &proxy{
		auth:         auth,
		store:        &pgStore{db: pool, s3: s3.NewFromConfig(cfg), bkt: bucket},
		upstream:     env("BEDROCK_ENDPOINT", "https://bedrock-runtime."+region+".amazonaws.com"),
		region:       region,
		creds:        newUserCreds(sts.NewFromConfig(cfg), mustEnv("BEDROCK_INVOKER_ROLE_ARN")).For,
		signer:       v4.NewSigner(),
		client:       &http.Client{Transport: &http.Transport{Proxy: nil, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 64}},
		defaultLimit: limit,
		promptLogs:   bucket != "",
		now:          time.Now,
		profiles:     profiles,
	}

	srv := &http.Server{Addr: env("LISTEN_ADDR", ":8080"), Handler: p.routes(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
		<-ch
		// Let in-flight turns finish (pod terminationGracePeriodSeconds is longer than this).
		ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	slog.Info("listening", "addr", srv.Addr, "upstream", p.upstream, "default_limit_usd", limit, "prompt_logs", p.promptLogs)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("serve", "err", err)
		os.Exit(1)
	}
	<-drained // ListenAndServe returns as soon as Shutdown starts
}
