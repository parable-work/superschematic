// Package imports implements cross-repository Superschematic schema bundles,
// lockfiles, OCI/Git/path resolution, isolated core loading, and TypeScript
// sentinel materialization.
package imports

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/fsutil"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	// BundleVersion is the supported schema bundle format version.
	BundleVersion = 1

	// BundleFileName is the canonical manifest file inside a bundle directory
	// or tarball.
	BundleFileName = "bundle.json"

	// BundleMediaType is the OCI layer media type for a Superschematic bundle.
	BundleMediaType = "application/vnd.superschematic.bundle.v1+json"

	// BundleConfigMediaType is the OCI config media type for a Superschematic bundle.
	BundleConfigMediaType = "application/vnd.superschematic.bundle.config.v1+json"
)

// Bundle is the portable, versioned contract exported by one Superschematic
// repository and consumed by another via [imports.<alias>].
type Bundle struct {
	Version      int                          `json:"version"`
	Source       BundleSource                 `json:"source"`
	Services     map[string]*BundleService    `json:"services"`
	Images       map[string]string            `json:"images,omitempty"`
	TaskSections map[string]BundleTaskSection `json:"taskSections,omitempty"`
	TypeScript   map[string]string            `json:"typescript,omitempty"`
}

// BundleSource records the upstream repository identity and the naming facts
// that consumers need to wire prebuilt binaries and TypeScript imports.
type BundleSource struct {
	Repo          string               `json:"repo,omitempty"`
	Rev           string               `json:"rev,omitempty"`
	Tag           string               `json:"tag,omitempty"`
	NpmScope      string               `json:"npmScope"`
	DerivedFields ir.DerivedFieldNames `json:"derivedFields"`
}

// BundleService holds one exported service's Schema IR, config, per-dialect
// SQL migrations, and optional prebuilt container artifacts.
type BundleService struct {
	Schema     *ir.Schema                   `json:"schema"`
	Config     *schemaconfig.SchemaConfig   `json:"config"`
	Migrations map[string]map[string]string `json:"migrations,omitempty"`
	Artifacts  map[string]BundleArtifact    `json:"artifacts,omitempty"`
}

// BundleArtifact is one prebuilt, digest-pinned container image for a
// deployable (server, worker:<Name>, job:<Name>, deriver:<Name>, app:<Name>).
type BundleArtifact struct {
	Image   string   `json:"image"`
	Command []string `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
}

// BundleTaskSection holds one exported [tasks.sections.<name>] JSON Schema pair.
type BundleTaskSection struct {
	File json.RawMessage `json:"file,omitempty"`
	Task json.RawMessage `json:"task,omitempty"`
}

var imageDigestPattern = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// Validate checks bundle structural invariants and digest formatting.
func (b *Bundle) Validate() error {
	if b == nil {
		return errors.New("bundle is nil")
	}
	if b.Version != BundleVersion {
		return fmt.Errorf("bundle version %d is not supported (want %d)", b.Version, BundleVersion)
	}
	if err := b.Source.DerivedFields.Validate(); err != nil {
		return fmt.Errorf("bundle source derivedFields: %w", err)
	}
	for _, svcName := range sortedKeys(b.Services) {
		svc := b.Services[svcName]
		if svc == nil || svc.Schema == nil || svc.Config == nil {
			return fmt.Errorf("bundle service %q is missing schema or config", svcName)
		}
		if svc.Schema.Name != svcName || svc.Config.Name != svcName {
			return fmt.Errorf("bundle service %q has mismatched names (schema=%q config=%q)", svcName, svc.Schema.Name, svc.Config.Name)
		}
		for _, depKey := range sortedKeys(svc.Artifacts) {
			art := svc.Artifacts[depKey]
			if !imageDigestPattern.MatchString(art.Image) {
				return fmt.Errorf("bundle service %q artifact %q image %q must be digest-pinned (<repo>@sha256:<64 hex>)", svcName, depKey, art.Image)
			}
		}
	}
	for _, imgName := range sortedKeys(b.Images) {
		ref := b.Images[imgName]
		if !imageDigestPattern.MatchString(ref) {
			return fmt.Errorf("bundle image %q ref %q must be digest-pinned (<repo>@sha256:<64 hex>)", imgName, ref)
		}
	}
	return nil
}

// MarshalBundle encodes b as deterministic, indented JSON with a trailing newline.
func MarshalBundle(b *Bundle) ([]byte, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(b)
	if err != nil {
		return nil, fmt.Errorf("marshal bundle: %w", err)
	}
	if data, err = indexesInVersionOne(data); err != nil {
		return nil, fmt.Errorf("marshal bundle: %w", err)
	}
	if data, err = json.MarshalIndent(json.RawMessage(data), "", "  "); err != nil {
		return nil, fmt.Errorf("marshal bundle: %w", err)
	}
	return append(data, '\n'), nil
}

// UnmarshalBundle decodes and validates a bundle JSON document.
func UnmarshalBundle(data []byte) (*Bundle, error) {
	data, err := indexesOfVersionOne(data)
	if err != nil {
		return nil, fmt.Errorf("unmarshal bundle: %w", err)
	}
	var b Bundle
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("unmarshal bundle: %w", err)
	}
	if b.Services == nil {
		b.Services = map[string]*BundleService{}
	}
	if err := b.Validate(); err != nil {
		return nil, err
	}
	return &b, nil
}

// ContentDigest returns "sha256:<hex>" of the canonical marshaled bundle bytes.
func ContentDigest(b *Bundle) (string, error) {
	data, err := MarshalBundle(b)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// WriteBundleDir writes bundle.json into dir atomically.
func WriteBundleDir(dir string, b *Bundle) error {
	data, err := MarshalBundle(b)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create bundle dir %s: %w", dir, err)
	}
	return fsutil.WriteFileAtomic(filepath.Join(dir, BundleFileName), data, 0o644)
}

// WriteBundleTarGz writes a deterministic gzip-compressed tarball holding bundle.json.
func WriteBundleTarGz(path string, b *Bundle) error {
	data, err := MarshalBundle(b)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: BundleFileName,
		Mode: 0o644,
		Size: int64(len(data)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, buf.Bytes(), 0o644)
}

// ReadBundle loads a Bundle from a bundle.json file, a directory containing
// bundle.json, or a .tar.gz / .tgz archive containing bundle.json.
func ReadBundle(path string) (*Bundle, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat bundle %s: %w", path, err)
	}
	if info.IsDir() {
		data, err := os.ReadFile(filepath.Join(path, BundleFileName))
		if err != nil {
			return nil, fmt.Errorf("read %s/%s: %w", path, BundleFileName, err)
		}
		return UnmarshalBundle(data)
	}
	if strings.HasSuffix(path, ".tar.gz") || strings.HasSuffix(path, ".tgz") {
		return readBundleTarGz(path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read bundle %s: %w", path, err)
	}
	return UnmarshalBundle(data)
}

func readBundleTarGz(path string) (*Bundle, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open bundle archive %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("open gzip %s: %w", path, err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar %s: %w", path, err)
		}
		if filepath.Base(hdr.Name) == BundleFileName && !hdr.FileInfo().IsDir() {
			data, err := io.ReadAll(io.LimitReader(tr, 64<<20))
			if err != nil {
				return nil, fmt.Errorf("read %s from %s: %w", BundleFileName, path, err)
			}
			return UnmarshalBundle(data)
		}
	}
	return nil, fmt.Errorf("bundle archive %s does not contain %s", path, BundleFileName)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
