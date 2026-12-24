package imports

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/parable-work/superschematic/fsutil"
)

const (
	// LockFileName is the committed lockfile beside superschematic.toml.
	LockFileName = "superschematic.lock"

	// LockVersion is the lockfile schema version.
	LockVersion = 1
)

// LockFile pins the resolved content digest and source metadata of every
// [imports.<alias>] entry in superschematic.toml.
type LockFile struct {
	Version int                  `json:"version"`
	Imports map[string]LockEntry `json:"imports"`
}

// LockEntry records one resolved import's provenance and content digest.
type LockEntry struct {
	Kind          string `json:"kind"`
	Source        string `json:"source"`
	Tag           string `json:"tag,omitempty"`
	Rev           string `json:"rev,omitempty"`
	Schemas       string `json:"schemas,omitempty"`
	Digest        string `json:"digest,omitempty"`
	ContentSHA256 string `json:"contentSha256"`
}

// NewLockFile creates an empty versioned LockFile.
func NewLockFile() *LockFile {
	return &LockFile{
		Version: LockVersion,
		Imports: map[string]LockEntry{},
	}
}

// MarshalLockFile renders deterministic JSON with a trailing newline.
func MarshalLockFile(lf *LockFile) ([]byte, error) {
	if lf == nil {
		return nil, errors.New("lockfile is nil")
	}
	if lf.Version == 0 {
		lf.Version = LockVersion
	}
	if lf.Imports == nil {
		lf.Imports = map[string]LockEntry{}
	}
	data, err := json.MarshalIndent(lf, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal %s: %w", LockFileName, err)
	}
	return append(data, '\n'), nil
}

// ReadLockFile loads <schemasRoot>/superschematic.lock. Returns (nil, os.ErrNotExist)
// when the file does not exist.
func ReadLockFile(schemasRoot string) (*LockFile, error) {
	path := filepath.Join(schemasRoot, LockFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var lf LockFile
	if err := json.Unmarshal(data, &lf); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if lf.Version != LockVersion {
		return nil, fmt.Errorf("%s has version %d; this binary reads version %d", path, lf.Version, LockVersion)
	}
	if lf.Imports == nil {
		lf.Imports = map[string]LockEntry{}
	}
	return &lf, nil
}

// WriteLockFile atomically writes <schemasRoot>/superschematic.lock.
func WriteLockFile(schemasRoot string, lf *LockFile) error {
	data, err := MarshalLockFile(lf)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(schemasRoot, LockFileName), data, 0o644)
}

// Equal reports whether two lock entries match identically.
func (e LockEntry) Equal(other LockEntry) bool {
	return e == other
}
