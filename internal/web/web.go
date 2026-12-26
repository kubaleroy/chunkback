package web

import (
	"context"
	"time"

	"github.com/kubaleroy/chunkback/internal/engine"
)

type Options struct {
	Listen       string
	AllowRestore bool
	Password     string
	Hosts        []string
	Every        time.Duration
	Version      string
	Logf         func(string, ...any)
}
type Server struct{}

func New(*engine.Engine, Options) (*Server, error) { return &Server{}, nil }
func (*Server) Run(ctx context.Context) error      { <-ctx.Done(); return nil }
func (*Server) SetError(error)                     {}
