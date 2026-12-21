package main

// `workspace-gateway migrate` and `workspace-gateway suspend` are the platform team's commands for every workspace of the
// install, run in a gateway pod (`just team-migrate <team>`), so they need no access beyond the gateway's own:
//
//	migrate   move each workspace to its persona's current template and egress policy, as a user's own update does
//	          (provision.go Upgrade): it ends suspended and cold-boots on next use, with /home/dev kept. -assign OLD=NEW also
//	          moves workspaces on persona OLD to NEW.
//	suspend   snapshot and suspend each running workspace, before maintenance that takes the workers away.
//
// Every workspace is tried; the exit status is 1 if any failed.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// fleetActors is what the commands need of Substrate.
type fleetActors interface {
	workspaceUpgrader
	ActorState(ctx context.Context, ref actorRef) (ateapi.ActorState, error)
	EgressPolicy(ctx context.Context, ref actorRef, persona string, opts egressOptions) error
	Suspend(ctx context.Context, ref actorRef) error
}

type fleet struct {
	reg    *pgRegistry
	actors fleetActors
	// template is the name of persona's current template in this configuration.
	template func(persona string, cfg workspaceConfig) (string, error)
	live     func(ctx context.Context, ref actorRef) (string, error)
	drain    time.Duration // how long gateway replicas may still serve a workspace from their cache
}

const fleetWorkers = 4

// each runs f for every ready workspace, a few at once, and prints one line for each.
func (f *fleet) each(ctx context.Context, do func(ctx context.Context, owner, ws *workspace) (string, error)) error {
	owners, err := f.reg.Users(ctx)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	sem := make(chan struct{}, fleetWorkers)
	for _, id := range owners {
		owner, err := f.reg.LookupUser(ctx, id)
		if err != nil || owner == nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, errors.Join(err, errNoWorkspace)))
			continue
		}
		all := []*workspace{owner}
		for _, name := range owner.Extras {
			x, err := f.reg.Extra(ctx, owner, name)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s/%s: %w", id, name, err))
				mu.Unlock()
			} else if x != nil {
				all = append(all, x)
			}
		}
		for _, ws := range all {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				what := ws.User + "/" + ws.Ref.name
				if ws.Status != statusReady {
					fmt.Printf("%-40s skipped: %s\n", what, ws.Status)
					return
				}
				ctx, cancel := context.WithTimeout(ctx, provisionTimeout)
				defer cancel()
				res, err := do(ctx, owner, ws)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", what, err))
					res = "FAILED: " + err.Error()
				}
				fmt.Printf("%-40s %s\n", what, res)
			})
		}
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (f *fleet) migrate(ctx context.Context, assign map[string]string) error {
	return f.each(ctx, func(ctx context.Context, owner, ws *workspace) (string, error) {
		persona := ws.Persona
		if to, ok := assign[persona]; ok {
			persona = to
		}
		opts := ownerEgress(owner)
		opts.workspaceConfig = ws.workspaceConfig
		want, err := f.template(persona, ws.workspaceConfig)
		if err != nil {
			return "", err
		}
		have, err := f.live(ctx, ws.Ref)
		if err != nil {
			return "", err
		}
		if have == want { // the policy applies to a running actor's next connections
			if err := f.actors.EgressPolicy(ctx, ws.Ref, persona, opts); err != nil {
				return "", err
			}
			return "current (" + want + ")", f.reg.SetPersona(ctx, ws.User, ws.Name, persona)
		}
		ok, err := f.reg.BeginUpdate(ctx, ws.User, ws.Name, "An admin is updating it", f.reg.now().Add(-staleUpdate))
		if err != nil || !ok {
			return "skipped: it is being updated already", err
		}
		select {
		case <-ctx.Done():
		case <-time.After(f.drain):
		}
		err = f.actors.Upgrade(ctx, ws.Ref, persona, opts, func(step string) {
			_ = f.reg.SetExtraStatus(ctx, ws.User, ws.Name, statusUpdating, step)
		})
		if err == nil {
			err = f.reg.SetPersona(ctx, ws.User, ws.Name, persona)
		}
		// Ready either way: on the new template, or still on the old one.
		done, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return have + " -> " + want, errors.Join(err, f.reg.SetExtraStatus(done, ws.User, ws.Name, statusReady, ""))
	})
}

func (f *fleet) suspend(ctx context.Context) error {
	return f.each(ctx, func(ctx context.Context, _, ws *workspace) (string, error) {
		st, err := f.actors.ActorState(ctx, ws.Ref)
		if err != nil || st != ateapi.ActorState_ACTOR_STATE_RUNNING {
			return "not running", err
		}
		return "suspended", f.actors.Suspend(ctx, ws.Ref)
	})
}

// fleetMain is `workspace-gateway migrate|suspend`.
func fleetMain(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	assign := map[string]string{}
	if cmd == "migrate" {
		fs.Func("assign", "OLD=NEW: move workspaces on persona OLD to NEW (repeatable)", func(v string) error {
			from, to, ok := strings.Cut(v, "=")
			if !ok || !personaName.MatchString(from) || !personaName.MatchString(to) {
				return errors.New("want OLD=NEW")
			}
			assign[from] = to
			return nil
		})
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	ctx := context.Background()
	reg, _, err := registryFromEnv(ctx)
	if err != nil {
		return err
	}
	defer reg.db.Close()
	d, err := routerDialerFromEnv(90 * time.Second)
	if err != nil {
		return err
	}
	prov, err := provisionerFromEnv(d)
	if err != nil {
		return err
	}
	f := &fleet{reg: reg, actors: prov, drain: defaultUpdateDrain,
		template: func(persona string, cfg workspaceConfig) (string, error) {
			t, err := prov.actorTemplate(persona, cfg)
			return t.GetMetadata().GetName(), err
		},
		live: func(ctx context.Context, ref actorRef) (string, error) {
			a, err := prov.Actor(ctx, ref)
			return a.GetActorTemplate().GetName(), err
		}}
	if cmd == "suspend" {
		return f.suspend(ctx)
	}
	return f.migrate(ctx, assign)
}
