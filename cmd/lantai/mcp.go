package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/mcpserver"
)

func runMCP(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f := flag.NewFlagSet("mcp", flag.ContinueOnError)
	f.SetOutput(stderr)
	server := f.String("server", os.Getenv("LANTAI_SERVER"), "HTTPS REST origin")
	session := f.String("session-file", os.Getenv("LANTAI_SESSION"), "private existing session file")
	workspace := f.String("workspace", "", "existing local workspace directory")
	handoffOnly := f.Bool("handoff-only", false, "offline stdio with only workset_handoff; requires --workspace, ignores remote settings")
	registry := f.String("extensions-registry", os.Getenv("LANTAI_EXTENSIONS"), "private local extension registry; projects installed, server-enabled commands (needs -workspace)")
	caFile := f.String("ca-file", os.Getenv("LANTAI_CA_FILE"), "PEM CA bundle for this client only")
	allowHTTP := f.Bool("allow-http", false, "allow loopback development HTTP")
	// Flag usage (including on parse errors) must not print environment
	// defaults containing private paths or the configured origin.
	for _, name := range []string{"server", "session-file", "extensions-registry", "ca-file"} {
		f.Lookup(name).DefValue = ""
	}
	if e := f.Parse(args); e != nil {
		if errors.Is(e, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if f.NArg() != 0 {
		return 2
	}
	if *handoffOnly {
		s, err := mcpserver.NewHandoffOnly(*workspace)
		if err != nil {
			fmt.Fprintln(stderr, "mcp: --handoff-only requires an existing --workspace directory")
			return 2
		}
		return serveStdio(ctx, s, stderr)
	}
	c, e := client.New(client.Config{BaseURL: *server, AllowHTTP: *allowHTTP, CAFile: *caFile})
	if e != nil {
		fmt.Fprintln(stderr, e)
		return 2
	}
	defer c.Close()
	token := os.Getenv("LANTAI_SESSION_TOKEN")
	if token == "" && *session != "" {
		var saved struct {
			Schema string `json:"schema"`
			Origin string `json:"origin"`
			Token  string `json:"token"`
		}
		if e = client.LoadState(*session, &saved); e != nil {
			fmt.Fprintln(stderr, "mcp: session file unavailable")
			return 3
		}
		if saved.Schema != "lantai.client-session/v1" || saved.Origin != c.Origin() {
			fmt.Fprintln(stderr, "mcp: session origin mismatch")
			return 2
		}
		token = saved.Token
	}
	if token == "" {
		fmt.Fprintln(stderr, "mcp: existing session required")
		return 5
	}
	if e = c.SetSessionToken(token); e != nil {
		return 2
	}
	if *registry != "" {
		if abs, err := filepath.Abs(*registry); err == nil {
			*registry = abs
		}
	}
	s, e := mcpserver.New(ctx, mcpserver.Config{Client: c, Workspace: *workspace, ExtensionsRegistry: *registry})
	if e != nil {
		fmt.Fprintln(stderr, "mcp: cannot initialize REST adapter:", e)
		return 3
	}
	return serveStdio(ctx, s, stderr)
}

func serveStdio(ctx context.Context, s *mcp.Server, stderr io.Writer) int {
	if e := s.Run(ctx, &mcp.StdioTransport{MaxLineLength: mcpserver.MaxRequestBytes}); e != nil && !errors.Is(e, context.Canceled) {
		fmt.Fprintln(stderr, "mcp: transport stopped")
		return 3
	}
	return 0
}
