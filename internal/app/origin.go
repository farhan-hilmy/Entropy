package app

import (
	"context"
	"os"
	"os/user"
	"strings"
	"sync"
)

// Origin says who started something and from where, for the run history.
type Origin struct {
	// Via is where the request came from: ui, mcp (with the agent's name,
	// e.g. "mcp: claude-code"), or api for anything else (curl, scripts).
	Via string
}

type originKey struct{}

// WithOrigin returns ctx carrying o; StartRun and Rerun record it on the run.
func WithOrigin(ctx context.Context, o Origin) context.Context {
	return context.WithValue(ctx, originKey{}, o)
}

// OriginOf is the origin ctx carries; api when it carries none.
func OriginOf(ctx context.Context) Origin {
	o, _ := ctx.Value(originKey{}).(Origin)
	if o.Via == "" {
		o.Via = "api"
	}
	return o
}

// osUser is the account Entropy runs as. Entropy only listens on this
// machine, so that is who started a run, whichever way they started it.
var osUser = sync.OnceValue(func() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		name := u.Username
		if i := strings.LastIndexAny(name, `\/`); i >= 0 { // DOMAIN\name on Windows
			name = name[i+1:]
		}
		return name
	}
	for _, k := range []string{"USER", "USERNAME"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
})
