package servergen

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/toolsenv"
)

// The prebuilt behaviors' core (D82, #657). A superschematic checkout pins,
// in its prebuilt.pin, the prerelease of each family of Rust build products
// the prebuilt-deps workflow publishes (scripts/prebuilt_deps.py): the key
// of the inputs its artifacts were built from and the SHA-256 of the
// manifest.json that lists each tarball's digest. When the checkout a
// TypeScript server's [paths] rules_typescript lies in pins a prebuilt rules
// family whose key is the one its own sources give, the image fetches the
// behaviors' core's WebAssembly module from that prerelease instead of
// building it from the engine's Cargo workspace; otherwise, with no pin, an
// empty one or one its sources have moved past, it builds the module as
// before.

// PrebuiltRepository is the GitHub repository whose releases hold the
// prebuilt families, scripts/prebuilt_deps.py's DEFAULT_REPO.
const PrebuiltRepository = "parable-work/superschematic"

// RulesPrebuiltArchive is the rules family's platform-independent tarball
// of the WebAssembly module, scripts/prebuilt_deps.py's rules-wasm artifact.
const RulesPrebuiltArchive = "rules-wasm.tar.gz"

const rulesSourcesFile = "prebuilt-rules.sources"

// rulesPrebuiltSources reads the same literal paths as rules_sources in
// scripts/prebuilt_deps.py. A checkout before the shared order-key crate
// lists paths relative to the engine workspace and keeps its original key.
func rulesPrebuiltSources(checkout string) (string, []string, bool) {
	base := "runtime/engine/rust"
	data, err := os.ReadFile(filepath.Join(checkout, rulesSourcesFile))
	if err != nil {
		return "", nil, false
	}
	var members []string
	for line := range strings.SplitSeq(string(data), "\n") {
		member := strings.TrimSpace(line)
		if member == "" || strings.HasPrefix(member, "#") {
			continue
		}
		if member == "@checkout" && len(members) == 0 && base != "" {
			base = ""
			continue
		}
		if member == "." || !fs.ValidPath(member) || strings.ContainsAny(member, "\\:*?[]\x00") {
			return "", nil, false
		}
		members = append(members, member)
	}
	return base, members, len(members) > 0
}

// tsRulesPrebuilt is the prerelease a checkout pins for the rules family,
// which the rules stage fetches the module from.
type tsRulesPrebuilt struct {
	// Key is the family's key, which names the prerelease, and
	// ManifestSHA256 the digest of its manifest.json, which lists the
	// tarball's.
	Key            string
	ManifestSHA256 string
}

// Tag is the prerelease's tag.
func (p *tsRulesPrebuilt) Tag() string { return "prebuilt-rules-" + p.Key }

// URL is where the prerelease's files download from.
func (p *tsRulesPrebuilt) URL() string {
	return "https://github.com/" + PrebuiltRepository + "/releases/download/" + p.Tag()
}

// Archive is RulesPrebuiltArchive, for the template.
func (p *tsRulesPrebuilt) Archive() string { return RulesPrebuiltArchive }

var (
	prebuiltKeyPattern    = regexp.MustCompile(`^[0-9a-f]{16}$`)
	prebuiltDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// pinnedRulesPrebuilt is the prerelease the superschematic checkout at
// checkout pins for the rules family, or nil when it pins none its sources
// key: no prebuilt.pin or tools.env, an empty or malformed rules line, or a
// key that is not the one the engine workspace's sources give, as after an
// edit the workflow has not published yet.
func pinnedRulesPrebuilt(checkout string) *tsRulesPrebuilt {
	pin := readPin(filepath.Join(checkout, "prebuilt.pin"))
	key, digest := pin["rules_key"], pin["rules_manifest_sha256"]
	if !prebuiltKeyPattern.MatchString(key) || !prebuiltDigestPattern.MatchString(digest) {
		return nil
	}
	if own, ok := rulesPrebuiltKey(checkout); !ok || own != key {
		return nil
	}
	return &tsRulesPrebuilt{Key: key, ManifestSHA256: digest}
}

// rulesPrebuiltKey is the rules family's key of the checkout at checkout,
// as `scripts/prebuilt_deps.py key rules` prints it: the digest of the
// engine workspace's sources that build superschematic-rules-wasm, with
// tools.env's RUST_VERSION. It is false when the checkout has no
// RUST_VERSION or its source list or a source cannot be read.
func rulesPrebuiltKey(checkout string) (string, bool) {
	pins, _ := toolsenv.ReadFile(filepath.Join(checkout, "tools.env"))
	rust := pins["RUST_VERSION"]
	if rust == "" {
		return "", false
	}
	base, members, ok := rulesPrebuiltSources(checkout)
	if !ok {
		return "", false
	}
	sources, err := prebuiltTreeDigest(filepath.Join(checkout, base), members)
	if err != nil {
		return "", false
	}
	return prebuiltKey("rules", map[string]string{"sources": sources, "rust": rust}), true
}

// readPin reads the KEY=VALUE lines of file, as scripts/prebuilt_deps.py
// reads prebuilt.pin (read_pin, skipping comments). tools.env is
// toolsenv's.
func readPin(file string) map[string]string {
	values := map[string]string{}
	data, err := os.ReadFile(file)
	if err != nil {
		return values
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		values[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return values
}

// prebuiltKey is a family's key: the first 16 hex digits of the SHA-256 of
// its inputs and name as compact JSON with sorted keys, Family.key in
// scripts/prebuilt_deps.py.
func prebuiltKey(family string, inputs map[string]string) string {
	canonical := map[string]string{"family": family}
	for k, v := range inputs {
		canonical[k] = v
	}
	// encoding/json sorts a map's keys and writes no spaces, as
	// json.dumps(sort_keys=True, separators=(",", ":")) does for ASCII.
	data, _ := json.Marshal(canonical)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

// prebuiltTreeDigest is tree_digest in scripts/prebuilt_deps.py: the SHA-256
// of the files under base that members name, each path and its content's
// digest in order. In a git checkout the files are the ones git does not
// ignore; elsewhere, every file.
func prebuiltTreeDigest(base string, members []string) (string, error) {
	var names []string
	cmd := exec.Command("git", append([]string{"-C", base, "ls-files", "--cached", "--others", "--exclude-standard", "-z", "--"}, members...)...)
	if out, err := cmd.Output(); err == nil {
		for _, name := range strings.Split(string(out), "\x00") {
			if name == "" {
				continue
			}
			if info, err := os.Stat(filepath.Join(base, filepath.FromSlash(name))); err == nil && info.Mode().IsRegular() {
				names = append(names, name)
			}
		}
	} else {
		for _, member := range members {
			p := filepath.Join(base, filepath.FromSlash(member))
			info, err := os.Stat(p)
			switch {
			case err != nil:
				continue
			case info.Mode().IsRegular():
				names = append(names, member)
			case info.IsDir():
				err := filepath.WalkDir(p, func(file string, d fs.DirEntry, err error) error {
					if err != nil {
						return err
					}
					if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() {
						rel, err := filepath.Rel(base, file)
						if err != nil {
							return err
						}
						names = append(names, filepath.ToSlash(rel))
					}
					return nil
				})
				if err != nil {
					return "", err
				}
			}
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	digest := sha256.New()
	for _, name := range names {
		f, err := os.Open(filepath.Join(base, filepath.FromSlash(name)))
		if err != nil {
			return "", err
		}
		file := sha256.New()
		_, err = io.Copy(file, f)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return "", err
		}
		digest.Write([]byte(name + "\x00"))
		digest.Write([]byte(hex.EncodeToString(file.Sum(nil)) + "\n"))
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
