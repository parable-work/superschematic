package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/fsutil"
	"github.com/parable-work/superschematic/internal/imports"
)

type exportFlags struct {
	out               string
	namingPath        string
	repo              string
	rev               string
	tag               string
	artifactsFile     string
	imagesFile        string
	includeMigrations bool
	allowInsecureOCI  bool
}

func newExportCmd(a *app) *cobra.Command {
	flags := &exportFlags{includeMigrations: true}
	cmd := &cobra.Command{
		Use:   "export <services-root>",
		Short: "Export a schema tree into a portable Superschematic bundle (dir, .tar.gz, .json, or oci://)",
		Long: `Export compiles all reusable services in <services-root> (DB, API, General,
Site, Bucket, MemoryStore) plus registered [tasks.sections.*] into a portable
versioned Schema Bundle (bundle.json).

Downstream repositories import the bundle via [imports.<alias>] in
superschematic.toml without running consumer extension checks on upstream
sources or locking superschematic binary versions together.

Output destinations (--out):
  - directory path: writes <dir>/bundle.json
  - *.json file: writes bundle JSON directly
  - *.tar.gz or *.tgz: writes a deterministic gzip tarball containing bundle.json
  - oci://<host>/<repo>:<tag>: pushes an OCI artifact and prints its manifest digest`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runExport(cmd, a, flags, args[0])
		},
	}
	cmd.Flags().StringVar(&flags.out, "out", "", "output destination: directory, .json, .tar.gz, or oci://<host>/<repo>:<tag>")
	_ = cmd.MarkFlagRequired("out")
	addNamingFlag(cmd, &flags.namingPath, "(default <services-root>/../superschematic.toml)")
	cmd.Flags().StringVar(&flags.repo, "repo", "", "source repository URL stamped into bundle.source.repo")
	cmd.Flags().StringVar(&flags.rev, "rev", "", "source git revision stamped into bundle.source.rev")
	cmd.Flags().StringVar(&flags.tag, "tag", "", "release tag stamped into bundle.source.tag")
	cmd.Flags().StringVar(&flags.artifactsFile, "artifacts", "", "JSON file mapping service -> deployable -> {image, command?, args?}")
	cmd.Flags().StringVar(&flags.imagesFile, "images", "", "JSON file mapping auxiliary image name -> <repo>@sha256:<digest>")
	cmd.Flags().BoolVar(&flags.includeMigrations, "migrations", true, "embed generated per-dialect SQL migrations for DB services")
	cmd.Flags().BoolVar(&flags.allowInsecureOCI, "allow-insecure-oci", false, "allow plain HTTP for localhost OCI registries")
	return cmd
}

func runExport(cmd *cobra.Command, _ *app, flags *exportFlags, servicesRootArg string) error {
	var artifacts map[string]map[string]imports.BundleArtifact
	if flags.artifactsFile != "" {
		data, err := os.ReadFile(flags.artifactsFile)
		if err != nil {
			return fmt.Errorf("read --artifacts %s: %w", flags.artifactsFile, err)
		}
		if err := json.Unmarshal(data, &artifacts); err != nil {
			return fmt.Errorf("parse --artifacts %s: %w", flags.artifactsFile, err)
		}
	}

	var images map[string]string
	if flags.imagesFile != "" {
		data, err := os.ReadFile(flags.imagesFile)
		if err != nil {
			return fmt.Errorf("read --images %s: %w", flags.imagesFile, err)
		}
		if err := json.Unmarshal(data, &images); err != nil {
			return fmt.Errorf("parse --images %s: %w", flags.imagesFile, err)
		}
	}

	tag := flags.tag
	ociRef, ociTag := "", ""
	if strings.HasPrefix(flags.out, "oci://") {
		withoutScheme := strings.TrimPrefix(flags.out, "oci://")
		lastSlash := strings.LastIndexByte(withoutScheme, '/')
		if lastSlash < 0 {
			return fmt.Errorf("--out %q: want oci://<host>/<repo>:<tag>", flags.out)
		}
		colon := strings.LastIndexByte(withoutScheme[lastSlash+1:], ':')
		if colon < 0 {
			if tag == "" {
				return fmt.Errorf("--out %q: OCI export requires a tag (oci://<host>/<repo>:<tag> or --tag)", flags.out)
			}
			ociRef = flags.out
			ociTag = tag
		} else {
			ociRef = "oci://" + withoutScheme[:lastSlash+1+colon]
			ociTag = withoutScheme[lastSlash+1+colon+1:]
			if tag == "" {
				tag = ociTag
			}
		}
	}

	bundle, err := imports.Export(imports.ExportOptions{
		ServicesRoot:      servicesRootArg,
		NamingPath:        flags.namingPath,
		Repo:              flags.repo,
		Rev:               flags.rev,
		Tag:               tag,
		Artifacts:         artifacts,
		Images:            images,
		IncludeMigrations: flags.includeMigrations,
		EnsureSentinels:   true,
	})
	if err != nil {
		return err
	}

	contentDigest, err := imports.ContentDigest(bundle)
	if err != nil {
		return err
	}

	switch {
	case ociRef != "":
		manifestDigest, err := imports.PushOCI(cmd.Context(), ociRef, ociTag, bundle, imports.OCIOptions{
			AllowInsecure: flags.allowInsecureOCI,
		})
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Pushed %s:%s (%s, content %s, %d services)\n",
			ociRef, ociTag, manifestDigest, contentDigest, len(bundle.Services))
		return nil
	case strings.HasSuffix(flags.out, ".tar.gz") || strings.HasSuffix(flags.out, ".tgz"):
		if err := imports.WriteBundleTarGz(flags.out, bundle); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Exported %s (%s, %d services)\n", flags.out, contentDigest, len(bundle.Services))
		return nil
	case strings.HasSuffix(flags.out, ".json"):
		data, err := imports.MarshalBundle(bundle)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(flags.out), 0o755); err != nil {
			return err
		}
		if err := fsutil.WriteFileAtomic(flags.out, data, 0o644); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Exported %s (%s, %d services)\n", flags.out, contentDigest, len(bundle.Services))
		return nil
	default:
		if err := imports.WriteBundleDir(flags.out, bundle); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Exported %s/%s (%s, %d services)\n", flags.out, imports.BundleFileName, contentDigest, len(bundle.Services))
		return nil
	}
}
