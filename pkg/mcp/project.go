package mcp

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const projectDescription = "Provide project_dir as an absolute project directory unless the client supplies one local MCP root."

type projectResolver struct {
	fixed string
	roots func(context.Context, mcplib.ListRootsRequest) (*mcplib.ListRootsResult, error)
}

func (r projectResolver) directory(ctx context.Context, path string) (string, error) {
	if r.fixed != "" {
		if path != "" && filepath.Clean(path) != filepath.Clean(r.fixed) {
			return "", fmt.Errorf("project_dir conflicts with --dir %q", r.fixed)
		}
		return r.fixed, nil
	}
	if path == "" {
		session, ok := server.ClientSessionFromContext(ctx).(server.SessionWithClientInfo)
		if !ok || session.GetClientCapabilities().Roots == nil {
			return "", fmt.Errorf("client does not advertise Roots: %s", projectDescription)
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		result, err := r.roots(ctx, mcplib.ListRootsRequest{Request: mcplib.Request{Method: string(mcplib.MethodListRoots)}})
		if err != nil {
			return "", fmt.Errorf("cannot discover project_dir: %w", err)
		}
		if result == nil || len(result.Roots) != 1 {
			return "", fmt.Errorf("expected exactly one MCP root; specify project_dir")
		}
		u, err := url.Parse(result.Roots[0].URI)
		if err != nil || u.Scheme != "file" || (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.HasPrefix(u.Path, "//") {
			return "", fmt.Errorf("expected a local file URI; specify project_dir")
		}
		path = u.Path
		if runtime.GOOS == "windows" {
			path = strings.TrimPrefix(path, "/")
		}
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("project_dir must be absolute")
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("project_dir: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("project_dir %q is not a directory", path)
	}
	return path, nil
}
