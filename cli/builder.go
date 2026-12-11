package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/release"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

const builderMCPProtocolVersion = "2024-11-05"

type builderMCPFlags struct {
	root    string
	baseRef string
}

// newBuilderCmd hosts the Plane 2 Builder Control Plane CLI subcommands.
func newBuilderCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "builder",
		Short: "Plane 2 Builder Control Plane tooling (MCP server for isolated platform evolution)",
		Long: `builder provides the Plane 2 platform-evolution control plane tools used by
the Builder Agent on isolated feature branches. It is strictly separated from
Plane 1 product runtimes and holds zero Production deployment secrets.`,
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(newBuilderMCPCmd(a))
	return cmd
}

func newBuilderMCPCmd(a *app) *cobra.Command {
	flags := &builderMCPFlags{}
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve Plane 2 Builder MCP tools over stdio JSON-RPC 2.0",
		Long: `mcp speaks Model Context Protocol (JSON-RPC 2.0 over line-delimited stdio)
exposing schema verification, codegen, migration safety analysis, branch status,
and SHA-pinned deploy approval spec assembly for Plane 2 Builder agents.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root := flags.root
			if root == "" {
				wd, err := os.Getwd()
				if err != nil {
					return err
				}
				root = wd
			}
			absRoot, err := filepath.Abs(root)
			if err != nil {
				return fmt.Errorf("--root: %w", err)
			}
			return serveBuilderMCP(cmd.Context(), a, absRoot, flags.baseRef, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&flags.root, "root", "", "workspace root directory the Builder MCP server operates within (default: current working directory)")
	cmd.Flags().StringVar(&flags.baseRef, "base-ref", "origin/main", "default base git ref used for diffs and migration analysis")
	return cmd
}

type builderRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type builderRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type builderRPCResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      json.RawMessage  `json:"id"`
	Result  any              `json:"result,omitempty"`
	Error   *builderRPCError `json:"error,omitempty"`
}

type builderToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type builderToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type builderMCPServer struct {
	app     *app
	root    string
	baseRef string
}

func serveBuilderMCP(ctx context.Context, a *app, rootDir, baseRef string, in io.Reader, out io.Writer) error {
	if baseRef == "" {
		baseRef = "origin/main"
	}
	srv := &builderMCPServer{
		app:     a,
		root:    filepath.Clean(rootDir),
		baseRef: baseRef,
	}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)

	for scanner.Scan() {
		if ctx != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req builderRPCRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			if werr := enc.Encode(builderRPCResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &builderRPCError{Code: -32700, Message: "parse error: " + err.Error()},
			}); werr != nil {
				return werr
			}
			continue
		}
		// JSON-RPC notifications have no id and receive no reply.
		isNotification := len(bytes.TrimSpace(req.ID)) == 0
		resp := srv.handleRequest(ctx, req)
		if isNotification {
			continue
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func (s *builderMCPServer) handleRequest(ctx context.Context, req builderRPCRequest) builderRPCResponse {
	id := req.ID
	if len(bytes.TrimSpace(id)) == 0 {
		id = json.RawMessage("null")
	}
	switch req.Method {
	case "initialize":
		return builderRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"protocolVersion": builderMCPProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "superschematic-builder",
					"version": release.Current().CLIVersion(),
					"plane":   "platform",
				},
			},
		}
	case "notifications/initialized":
		return builderRPCResponse{JSONRPC: "2.0", ID: id, Result: map[string]any{}}
	case "ping":
		return builderRPCResponse{JSONRPC: "2.0", ID: id, Result: map[string]any{}}
	case "tools/list":
		return builderRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"tools": builderToolDefinitions(),
			},
		}
	case "tools/call":
		var params builderToolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return builderRPCResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &builderRPCError{Code: -32602, Message: "invalid params: " + err.Error()},
			}
		}
		result, toolErr := s.callTool(ctx, params.Name, params.Arguments)
		if toolErr != nil {
			return builderRPCResponse{
				JSONRPC: "2.0",
				ID:      id,
				Result: map[string]any{
					"isError": true,
					"content": []map[string]any{
						{"type": "text", "text": toolErr.Error()},
					},
				},
			}
		}
		text, err := marshalCompactNoEscape(result)
		if err != nil {
			return builderRPCResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &builderRPCError{Code: -32603, Message: "encoding tool result: " + err.Error()},
			}
		}
		return builderRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": text},
				},
				"structuredContent": result,
			},
		}
	default:
		return builderRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &builderRPCError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func builderToolDefinitions() []builderToolDef {
	return []builderToolDef{
		{
			Name:        "builder.check",
			Description: "Run superschematic schema verification in-process and return structured diagnostics.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":       map[string]any{"type": "string", "description": "Service directory or services root inside the Builder workspace."},
					"namingPath": map[string]any{"type": "string", "description": "Optional superschematic.toml path."},
				},
			},
		},
		{
			Name:        "builder.build_all",
			Description: "Run superschematic build-all across all schema services inside the Builder workspace.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"servicesRoot": map[string]any{"type": "string", "description": "Services root directory (default: schemas/services)."},
					"out":          map[string]any{"type": "string", "description": "Output directory override."},
					"namingPath":   map[string]any{"type": "string", "description": "Optional superschematic.toml path."},
					"skipFormat":   map[string]any{"type": "boolean", "description": "Skip generated file formatting."},
				},
			},
		},
		{
			Name:        "builder.analyze_migrations",
			Description: "Classify schema or SQL migrations as safe, warn, or blocked and compute the pinned sha256 migrationHash.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serviceDir":       map[string]any{"type": "string", "description": "DB service directory to diff and analyze."},
					"sql":              map[string]any{"type": "string", "description": "Inline SQL migration text to analyze."},
					"sqlFile":          map[string]any{"type": "string", "description": "Path to a SQL file inside the Builder workspace."},
					"from":             map[string]any{"type": "string", "description": "Previous service directory or model JSON."},
					"fromRef":          map[string]any{"type": "string", "description": "Git ref to compare against (defaults to server --base-ref)."},
					"dialect":          map[string]any{"type": "string", "enum": []string{"postgres", "sqlite"}},
					"allow":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"allowDestructive": map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "builder.git_status",
			Description: "Inspect the Builder workspace branch, HEAD commitSha, dirty state, changed files, and unified diff against the base ref.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"baseRef":      map[string]any{"type": "string", "description": "Base git ref for diffing (defaults to server --base-ref)."},
					"maxDiffBytes": map[string]any{"type": "integer", "description": "Maximum unified diff bytes to return (default 16384)."},
				},
			},
		},
		{
			Name:        "builder.build_deploy_approval_spec",
			Description: "Assemble a SHA- and migrationHash-pinned declarative AgentActionSpec for human platform.deploy approval. Refuses protected branches, failed checks, and blocked destructive migrations.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":             map[string]any{"type": "string"},
					"summary":           map[string]any{"type": "string"},
					"branch":            map[string]any{"type": "string"},
					"commitSha":         map[string]any{"type": "string"},
					"migrationHash":     map[string]any{"type": "string"},
					"migrationVerdict":  map[string]any{"type": "string", "enum": []string{"safe", "warn", "blocked"}},
					"migrationMarkdown": map[string]any{"type": "string"},
					"diff":              map[string]any{"type": "string"},
					"previewUrl":        map[string]any{"type": "string"},
					"targetEnvironment": map[string]any{"type": "string"},
					"approvalId":        map[string]any{"type": "string"},
					"checksPassed":      map[string]any{"type": "boolean"},
					"checks": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name":   map[string]any{"type": "string"},
								"status": map[string]any{"type": "string", "enum": []string{"passed", "failed", "warn"}},
								"detail": map[string]any{"type": "string"},
							},
						},
					},
				},
			},
		},
	}
}

func (s *builderMCPServer) resolveWithinRoot(raw string) (string, error) {
	if raw == "" {
		return s.root, nil
	}
	candidate := raw
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(s.root, candidate)
	}
	cleaned := filepath.Clean(candidate)
	rel, err := filepath.Rel(s.root, cleaned)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", raw, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes builder workspace root %q", raw, s.root)
	}
	return cleaned, nil
}

func (s *builderMCPServer) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (any, error) {
	switch name {
	case "builder.check":
		return s.toolCheck(rawArgs)
	case "builder.build_all":
		return s.toolBuildAll(rawArgs)
	case "builder.analyze_migrations":
		return s.toolAnalyzeMigrations(ctx, rawArgs)
	case "builder.git_status":
		return s.toolGitStatus(ctx, rawArgs)
	case "builder.build_deploy_approval_spec":
		return s.toolBuildDeployApprovalSpec(ctx, rawArgs)
	default:
		return nil, fmt.Errorf("unknown builder tool %q", name)
	}
}

func decodeToolArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return json.Unmarshal(trimmed, dst)
}

func (s *builderMCPServer) toolCheck(rawArgs json.RawMessage) (any, error) {
	var args struct {
		Path       string `json:"path"`
		NamingPath string `json:"namingPath"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	target := args.Path
	if target == "" {
		if info, err := os.Stat(filepath.Join(s.root, "schemas", "services")); err == nil && info.IsDir() {
			target = filepath.Join(s.root, "schemas", "services")
		} else {
			target = s.root
		}
	} else {
		var err error
		target, err = s.resolveWithinRoot(target)
		if err != nil {
			return nil, err
		}
	}
	namingPath := ""
	if args.NamingPath != "" {
		var err error
		namingPath, err = s.resolveWithinRoot(args.NamingPath)
		if err != nil {
			return nil, err
		}
	}
	checker, err := newChecker(s.app, namingPath, target)
	if err != nil {
		return nil, err
	}
	return checker.runSettled(nil), nil
}

func (s *builderMCPServer) toolBuildAll(rawArgs json.RawMessage) (any, error) {
	var args struct {
		ServicesRoot string `json:"servicesRoot"`
		Out          string `json:"out"`
		NamingPath   string `json:"namingPath"`
		SkipFormat   bool   `json:"skipFormat"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	servicesRoot := args.ServicesRoot
	if servicesRoot == "" {
		servicesRoot = filepath.Join(s.root, "schemas", "services")
	} else {
		var err error
		servicesRoot, err = s.resolveWithinRoot(servicesRoot)
		if err != nil {
			return nil, err
		}
	}
	flags := &buildAllFlags{
		skipFormat: args.SkipFormat,
	}
	if args.Out != "" {
		resolved, err := s.resolveWithinRoot(args.Out)
		if err != nil {
			return nil, err
		}
		flags.out = resolved
	}
	if args.NamingPath != "" {
		resolved, err := s.resolveWithinRoot(args.NamingPath)
		if err != nil {
			return nil, err
		}
		flags.namingPath = resolved
	}

	var stdout, stderr bytes.Buffer
	dummy := &cobra.Command{}
	dummy.SetOut(&stdout)
	dummy.SetErr(&stderr)
	err := runBuildAll(dummy, s.app, flags, servicesRoot)
	outRoot := flags.out
	if outRoot == "" {
		outRoot = filepath.Clean(filepath.Join(servicesRoot, "..", "dist"))
	}
	if err != nil {
		return map[string]any{
			"ok":           false,
			"servicesRoot": servicesRoot,
			"outputRoot":   outRoot,
			"output":       strings.TrimSpace(stdout.String()),
			"stderr":       strings.TrimSpace(stderr.String()),
			"error":        err.Error(),
		}, nil
	}
	return map[string]any{
		"ok":           true,
		"servicesRoot": servicesRoot,
		"outputRoot":   outRoot,
		"output":       strings.TrimSpace(stdout.String()),
	}, nil
}

func (s *builderMCPServer) toolAnalyzeMigrations(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ServiceDir       string   `json:"serviceDir"`
		SQL              string   `json:"sql"`
		SQLFile          string   `json:"sqlFile"`
		From             string   `json:"from"`
		FromRef          string   `json:"fromRef"`
		Dialect          string   `json:"dialect"`
		Allow            []string `json:"allow"`
		AllowDestructive bool     `json:"allowDestructive"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	opts := sqlmigrate.SafetyOptions{
		Allow:            args.Allow,
		AllowDestructive: args.AllowDestructive,
	}
	if args.SQL != "" {
		return sqlmigrate.AnalyzeSQL(args.SQL, opts), nil
	}
	if args.SQLFile != "" {
		path, err := s.resolveWithinRoot(args.SQLFile)
		if err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading sqlFile: %w", err)
		}
		return sqlmigrate.AnalyzeSQL(string(raw), opts), nil
	}
	if args.ServiceDir == "" {
		return nil, errors.New("builder.analyze_migrations requires sql, sqlFile, or serviceDir")
	}
	svcDir, err := s.resolveWithinRoot(args.ServiceDir)
	if err != nil {
		return nil, err
	}
	dialect := args.Dialect
	if dialect == "" {
		dialect = string(sqlmigrate.Postgres)
	}
	fromRef := args.FromRef
	if fromRef == "" && args.From == "" {
		fromRef = s.baseRef
	}
	fromPath := ""
	if args.From != "" {
		fromPath, err = s.resolveWithinRoot(args.From)
		if err != nil {
			return nil, err
		}
	}
	var stdout, stderr bytes.Buffer
	dummy := &cobra.Command{}
	dummy.SetContext(ctx)
	dummy.SetOut(&stdout)
	dummy.SetErr(&stderr)
	plan, err := planServiceForAnalyze(dummy, s.app, &migrateAnalyzeFlags{
		from:    fromPath,
		fromRef: fromRef,
		dialect: dialect,
	}, svcDir)
	if err != nil {
		return nil, err
	}
	return sqlmigrate.AnalyzePlan(plan, opts)
}

type builderGitStatusResult struct {
	Branch            string   `json:"branch"`
	CommitSHA         string   `json:"commitSha"`
	OnProtectedBranch bool     `json:"onProtectedBranch"`
	Dirty             bool     `json:"dirty"`
	ChangedFiles      []string `json:"changedFiles"`
	DiffStat          string   `json:"diffStat,omitempty"`
	Diff              string   `json:"diff,omitempty"`
	Truncated         bool     `json:"truncated,omitempty"`
}

func isProtectedBranch(branch string) bool {
	b := strings.ToLower(strings.TrimSpace(branch))
	return b == "" || b == "main" || b == "master" || b == "head"
}

func (s *builderMCPServer) inspectGitStatus(ctx context.Context, baseRef string, maxDiffBytes int) (*builderGitStatusResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if baseRef == "" {
		baseRef = s.baseRef
	}
	if maxDiffBytes <= 0 {
		maxDiffBytes = 16384
	}
	branch, err := gitOutput(ctx, s.root, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("reading git branch: %w", err)
	}
	sha, err := gitOutput(ctx, s.root, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("reading HEAD commitSha: %w", err)
	}
	porcelain, err := gitOutput(ctx, s.root, "status", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("reading git status: %w", err)
	}
	var changed []string
	if porcelain != "" {
		for _, line := range strings.Split(porcelain, "\n") {
			if len(line) > 3 {
				changed = append(changed, strings.TrimSpace(line[3:]))
			}
		}
	}
	res := &builderGitStatusResult{
		Branch:            branch,
		CommitSHA:         sha,
		OnProtectedBranch: isProtectedBranch(branch),
		Dirty:             len(changed) > 0,
		ChangedFiles:      changed,
	}
	if res.ChangedFiles == nil {
		res.ChangedFiles = []string{}
	}
	// Diff against baseRef if it is a commit of this repository, otherwise
	// against HEAD. baseRef comes from the MCP client: it is read past
	// --end-of-options and resolved to its commit's id, so git diff is given
	// a hex id, never text it could take for an option (--output=<path>
	// writes a file).
	base := "HEAD"
	if commit, err := gitOutput(ctx, s.root, "rev-parse", "--verify", "--quiet", "--end-of-options", baseRef+"^{commit}"); err == nil && commit != "" {
		base = commit
	}
	diffArgs := []string{"diff", "--no-color", base}
	statArgs := []string{"diff", "--stat", base}
	if stat, err := gitOutput(ctx, s.root, statArgs...); err == nil {
		res.DiffStat = stat
	}
	if diff, err := gitOutput(ctx, s.root, diffArgs...); err == nil {
		if len(diff) > maxDiffBytes {
			res.Diff = diff[:maxDiffBytes] + "\n... (diff truncated)"
			res.Truncated = true
		} else {
			res.Diff = diff
		}
	}
	return res, nil
}

func (s *builderMCPServer) toolGitStatus(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		BaseRef      string `json:"baseRef"`
		MaxDiffBytes int    `json:"maxDiffBytes"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	return s.inspectGitStatus(ctx, args.BaseRef, args.MaxDiffBytes)
}

type builderDeployCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// ComputeDeployPinHash returns the deterministic SHA-256 pin binding a deploy
// approval to the exact branch, commit SHA, migration hash, and target
// environment. It matches the TypeScript runtime's computeDeployPinHash byte
// for byte.
func ComputeDeployPinHash(branch, commitSHA, migrationHash, targetEnvironment string) string {
	type payload struct {
		Branch            string `json:"branch"`
		CommitSHA         string `json:"commitSha"`
		MigrationHash     string `json:"migrationHash"`
		TargetEnvironment string `json:"targetEnvironment"`
	}
	encoded, _ := marshalCompactNoEscape(payload{
		Branch:            branch,
		CommitSHA:         commitSHA,
		MigrationHash:     migrationHash,
		TargetEnvironment: targetEnvironment,
	})
	sum := sha256.Sum256([]byte(encoded))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *builderMCPServer) toolBuildDeployApprovalSpec(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Title             string               `json:"title"`
		Summary           string               `json:"summary"`
		Branch            string               `json:"branch"`
		CommitSHA         string               `json:"commitSha"`
		MigrationHash     string               `json:"migrationHash"`
		MigrationVerdict  string               `json:"migrationVerdict"`
		MigrationMarkdown string               `json:"migrationMarkdown"`
		Diff              string               `json:"diff"`
		PreviewURL        string               `json:"previewUrl"`
		TargetEnvironment string               `json:"targetEnvironment"`
		ApprovalID        string               `json:"approvalId"`
		ChecksPassed      *bool                `json:"checksPassed"`
		Checks            []builderDeployCheck `json:"checks"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}

	if args.Branch == "" || args.CommitSHA == "" {
		status, err := s.inspectGitStatus(ctx, s.baseRef, 16384)
		if err == nil {
			if args.Branch == "" {
				args.Branch = status.Branch
			}
			if args.CommitSHA == "" {
				args.CommitSHA = status.CommitSHA
			}
			if args.Diff == "" {
				args.Diff = status.Diff
			}
		}
	}

	if isProtectedBranch(args.Branch) {
		return nil, fmt.Errorf("protected branch %q cannot be used for Builder deploy approval; work on an isolated feature branch", args.Branch)
	}
	if strings.TrimSpace(args.CommitSHA) == "" {
		return nil, errors.New("commitSha is required to pin a deploy approval")
	}
	if args.ChecksPassed != nil && !*args.ChecksPassed {
		return nil, errors.New("cannot build deploy approval spec while automated verification checks are failing")
	}
	for _, chk := range args.Checks {
		if chk.Status == "failed" {
			return nil, fmt.Errorf("cannot build deploy approval spec: check %q failed", chk.Name)
		}
	}
	if strings.EqualFold(strings.TrimSpace(args.MigrationVerdict), string(sqlmigrate.SafetyBlocked)) {
		return nil, errors.New("cannot build deploy approval spec: migration safety analyzer verdict is blocked (destructive DDL requires explicit override)")
	}

	targetEnv := strings.TrimSpace(args.TargetEnvironment)
	if targetEnv == "" {
		targetEnv = "production"
	}
	migrationHash := strings.TrimSpace(args.MigrationHash)
	if migrationHash == "" {
		migrationHash = "sha256:none"
	}
	pinHash := ComputeDeployPinHash(args.Branch, args.CommitSHA, migrationHash, targetEnv)

	approvalID := strings.TrimSpace(args.ApprovalID)
	if approvalID == "" {
		shortPin := strings.TrimPrefix(pinHash, "sha256:")
		if len(shortPin) > 24 {
			shortPin = shortPin[:24]
		}
		approvalID = "deploy-" + shortPin
	}

	shortSHA := args.CommitSHA
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	title := strings.TrimSpace(args.Title)
	if title == "" {
		title = fmt.Sprintf("Approve %s deploy (%s)", targetEnv, shortSHA)
	}
	summary := strings.TrimSpace(args.Summary)
	if summary == "" {
		summary = fmt.Sprintf("Promote branch %s at commit %s to %s (migration %s)", args.Branch, shortSHA, targetEnv, migrationHash)
	}
	reason := fmt.Sprintf("Human platform.deploy approval required to promote %s (%s) to %s. Pin: %s.", args.Branch, shortSHA, targetEnv, pinHash)

	diffBlock := map[string]any{
		"id":            "deploy_diff",
		"type":          "diff_preview",
		"summary":       summary,
		"commitSha":     args.CommitSHA,
		"migrationHash": migrationHash,
	}
	if args.Diff != "" {
		diff := args.Diff
		if len(diff) > 65536 {
			diff = diff[:65500] + "\n... (truncated)"
		}
		diffBlock["diff"] = diff
	}
	if args.MigrationMarkdown != "" {
		mp := args.MigrationMarkdown
		if len(mp) > 65536 {
			mp = mp[:65500] + "\n... (truncated)"
		}
		diffBlock["migrationPlan"] = mp
	}
	if args.PreviewURL != "" {
		diffBlock["previewUrl"] = args.PreviewURL
	}
	if len(args.Checks) > 0 {
		diffBlock["checks"] = args.Checks
	}

	actionSpec := map[string]any{
		"context": map[string]any{
			"title":   title,
			"reason":  reason,
			"summary": summary,
		},
		"blocks": []map[string]any{
			diffBlock,
			{
				"id":          "deploy_approval",
				"type":        "approval",
				"label":       fmt.Sprintf("Approve deploy of %s to %s", shortSHA, targetEnv),
				"description": fmt.Sprintf("Pinned to commitSha=%s and migrationHash=%s (pin=%s)", args.CommitSHA, migrationHash, pinHash),
				"approvalId":  approvalID,
				"permission":  "platform.deploy",
				"required":    true,
			},
			{
				"id":          "operator_notes",
				"type":        "text",
				"label":       "Operator Notes (optional)",
				"placeholder": "Optional release note or rollback memo",
				"multiline":   true,
				"required":    false,
			},
		},
	}

	return map[string]any{
		"pinHash":           pinHash,
		"approvalId":        approvalID,
		"branch":            args.Branch,
		"commitSha":         args.CommitSHA,
		"migrationHash":     migrationHash,
		"targetEnvironment": targetEnv,
		"previewUrl":        args.PreviewURL,
		"actionSpec":        actionSpec,
	}, nil
}

func marshalCompactNoEscape(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
