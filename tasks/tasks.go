// Package tasks is the shape of the task file and of the plan (D203): what
// a Tasks schema's build writes into the repository, and what `tasks plan`
// prints for a commit. A reader in Go decodes them with this package. A
// reader in another language generates its types from the JSON Schemas
// FileSchema and PlanSchema return, which `json-schema --task-file` and
// `--task-plan` print, so nobody writes a mirror of either shape by hand.
//
// The package imports nothing of the compiler, so a forge links it without
// the generators.
package tasks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// FileVersion is the version of the task file this package writes and the
// newest it reads. PlanVersion is the plan's. A reader refuses a newer
// version and an unknown field, and names it (Decode, DecodePlan).
const (
	FileVersion = 2
	PlanVersion = 2
)

// KeyVersion is the version of the input key's definition. A change to
// what a key covers, or to how it is encoded, raises it, and no key of one
// version equals a key of another.
const KeyVersion = 4

// FileName is the task file's name in its install directory.
const FileName = "tasks.json"

// The input kinds the core resolves.
const (
	InputPath   = "path"
	InputSchema = "schema"
)

// The output kinds.
const (
	OutputPaths = "paths"
	OutputImage = "image"
	OutputValue = "value"
)

// OutputKeyBy values control how a downstream task's key reads an output:
// by the producer's input key (the default) or by the output's content digest.
const (
	OutputKeyByKey     = "key"
	OutputKeyByContent = "content"
)

// Await kinds describe what value a runner supplies for an awaited upstream
// output when completing a pending task's preKey.
const (
	AwaitByContent = "content"
	AwaitByKey     = "key"
)

// Edge resolution modes for family references (#936).
const (
	EdgeByUnit     = "unit"
	EdgeByCovering = "covering"
)

// Family unit naming modes (#936).
const (
	FamilyNameDir      = "dir"
	FamilyNameManifest = "manifest"
)

// Supported test report formats.
const (
	TestReportJUnit = "junit"
)

// PlatformSlug converts a platform string such as `darwin/arm64` into a
// hyphen-joined name segment (`darwin-arm64`) valid under NamePattern.
func PlatformSlug(platform string) string {
	return strings.NewReplacer("/", "-", "_", "-").Replace(platform)
}

// SplitPlatform splits a platform string (`os/arch` or `os/arch/variant`)
// into its operating system and architecture parts.
func SplitPlatform(platform string) (osName, arch string) {
	osName, arch, _ = strings.Cut(platform, "/")
	return osName, arch
}

// PlatformProfile holds per-platform defaults declared on `@tasks` (#1142):
// either a container Image or a non-container Toolchain digest (mutually
// exclusive), plus default task Sections shallow-merged beneath task/family
// sections.
type PlatformProfile struct {
	Image     string                     `json:"image,omitempty"`
	Toolchain string                     `json:"toolchain,omitempty"`
	Sections  map[string]json.RawMessage `json:"sections,omitempty"`
}

// File is the task file: a repository's tasks at a commit.
type File struct {
	// Version is FileVersion.
	Version int `json:"version"`

	// Image is the digest of the image a task runs from unless it names
	// its own, and the image that holds the plan command. Toolchain is the
	// digest of a pinned non-container environment a task runs in unless it
	// names its own; Image and Toolchain are mutually exclusive. Platform is
	// the platform a task runs on unless it names its own. Platforms holds
	// per-platform profiles keyed by platform string (#1142).
	Image     string                     `json:"image,omitempty"`
	Toolchain string                     `json:"toolchain,omitempty"`
	Platform  string                     `json:"platform,omitempty"`
	Platforms map[string]PlatformProfile `json:"platforms,omitempty"`

	// Tasks are the tasks by name.
	Tasks map[string]Task `json:"tasks"`

	// Families are the task families by name, each expanded per unit when
	// `tasks plan` runs (#936).
	Families map[string]Family `json:"families,omitempty"`

	// Sections holds, by section name, the part of each section that
	// belongs to the file. Only the reader that registered a section reads
	// it, and a reader skips a section it did not register.
	Sections map[string]json.RawMessage `json:"sections,omitempty"`
}

// Task is one unit of work. Every field but After and Sections is a work
// field: the input key reads it.
type Task struct {
	// Run is the command, an argument list. Nothing starts a shell.
	Run []string `json:"run"`

	// Inputs are what the task reads of the commit.
	Inputs []Input `json:"inputs,omitempty"`

	// Uses are the outputs of other tasks this one reads. A runner puts
	// each in place, from the bytes stored under the other task's key,
	// before the command starts.
	Uses []Use `json:"uses,omitempty"`

	// After names the tasks that must pass before this one starts, and
	// from which it reads nothing.
	After []string `json:"after,omitempty"`

	// Outputs are the named results the task declares.
	Outputs []Output `json:"outputs,omitempty"`

	// TestReports are test reports ingested and validated after the task runs.
	TestReports []TestReport `json:"testReports,omitempty"`

	// Services are the service containers the task runs beside.
	Services []Service `json:"services,omitempty"`

	// Env is the environment the command starts with.
	Env map[string]string `json:"env,omitempty"`

	// Image, Toolchain, Platform, and Platforms replace the file's for this
	// task. Image and Toolchain are mutually exclusive; setting one suppresses
	// the file's default for the other. Platform and Platforms are mutually
	// exclusive.
	Image     string   `json:"image,omitempty"`
	Toolchain string   `json:"toolchain,omitempty"`
	Platform  string   `json:"platform,omitempty"`
	Platforms []string `json:"platforms,omitempty"`

	// Hermetic is false for a task whose result its inputs do not decide.
	// It has no key and is never reused, and its outputs are a run's.
	Hermetic bool `json:"hermetic"`

	// Sections holds, by section name, the part of each section that
	// belongs to this task.
	Sections map[string]json.RawMessage `json:"sections,omitempty"`
}

// Input is one input: the kind of the resolver that turns it into tracked
// files, and the spec that resolver reads. Kind and Spec are open: a
// resolver an extension registers adds a kind and checks its own spec.
type Input struct {
	Kind string          `json:"kind"`
	Spec json.RawMessage `json:"spec,omitempty"`
}

// Use is one output of another task or of a task family (#936, #1142).
// Concrete plans always hold Task and Output alone.
type Use struct {
	Task     string `json:"task,omitempty"`
	Family   string `json:"family,omitempty"`
	Output   string `json:"output"`
	By       string `json:"by,omitempty"`
	Optional bool   `json:"optional,omitempty"`
	Platform string `json:"platform,omitempty"`
}

// FamilyAfter is one ordering edge of a task family: a task, a whole
// family, or a family by unit (#936, #1142).
type FamilyAfter struct {
	Task     string `json:"task,omitempty"`
	Family   string `json:"family,omitempty"`
	By       string `json:"by,omitempty"`
	Optional bool   `json:"optional,omitempty"`
	Platform string `json:"platform,omitempty"`
}

// FamilyOver names the resolver and unit set a family expands over (#936).
type FamilyOver struct {
	Kind       string          `json:"kind"`
	Spec       json.RawMessage `json:"spec,omitempty"`
	Include    []string        `json:"include,omitempty"`
	Exclude    []string        `json:"exclude,omitempty"`
	Holds      []string        `json:"holds,omitempty"`
	Name       string          `json:"name,omitempty"`
	AllowEmpty bool            `json:"allowEmpty,omitempty"`
}

// FamilyUnitOverride holds per-unit overrides for one discovered unit of a
// task family (#1138). Run replaces the family's run; Inputs, Uses, and After
// append to the family's lists; Env shallow-merges onto the family's env; and
// Sections shallow-merges per section onto the family's sections.
type FamilyUnitOverride struct {
	Run      []string                   `json:"run,omitempty"`
	Inputs   []Input                    `json:"inputs,omitempty"`
	Uses     []Use                      `json:"uses,omitempty"`
	After    []FamilyAfter              `json:"after,omitempty"`
	Env      map[string]string          `json:"env,omitempty"`
	Sections map[string]json.RawMessage `json:"sections,omitempty"`
}

// Family declares a task template expanded per unit when `tasks plan` runs (#936).
type Family struct {
	Over          FamilyOver                            `json:"over"`
	Run           []string                              `json:"run"`
	Inputs        []Input                               `json:"inputs,omitempty"`
	Uses          []Use                                 `json:"uses,omitempty"`
	After         []FamilyAfter                         `json:"after,omitempty"`
	Outputs       []Output                              `json:"outputs,omitempty"`
	TestReports   []TestReport                          `json:"testReports,omitempty"`
	Services      []Service                             `json:"services,omitempty"`
	Env           map[string]string                     `json:"env,omitempty"`
	Image         string                                `json:"image,omitempty"`
	Toolchain     string                                `json:"toolchain,omitempty"`
	Platform      string                                `json:"platform,omitempty"`
	Platforms     []string                              `json:"platforms,omitempty"`
	Hermetic      bool                                  `json:"hermetic"`
	Sections      map[string]json.RawMessage            `json:"sections,omitempty"`
	UnitSections  map[string]map[string]json.RawMessage `json:"unitSections,omitempty"`
	UnitOverrides map[string]FamilyUnitOverride         `json:"unitOverrides,omitempty"`
}

// Output is one named result: the files at Paths, an image's digest, or a
// value.
type Output struct {
	Name  string   `json:"name"`
	Kind  string   `json:"kind"`
	Paths []string `json:"paths,omitempty"`
	KeyBy string   `json:"keyBy,omitempty"`
}

// OutputKeyBy returns the effective keying mode for the output:
// OutputKeyByKey when KeyBy is empty, otherwise KeyBy.
func (o Output) OutputKeyBy() string {
	if o.KeyBy == "" {
		return OutputKeyByKey
	}
	return o.KeyBy
}

// Service is one service container, by its image's digest.
type Service struct {
	Name       string   `json:"name"`
	Image      string   `json:"image"`
	Command    []string `json:"command,omitempty"`
	Privileged bool     `json:"privileged,omitempty"`
}

// TestReport declares test report files produced by a task and optional
// assertions enforced after the task runs.
type TestReport struct {
	Format             string   `json:"format"`
	Paths              []string `json:"paths"`
	MinTests           int      `json:"minTests,omitempty"`
	MinPassed          int      `json:"minPassed,omitempty"`
	ForbidSkipPatterns []string `json:"forbidSkipPatterns,omitempty"`
}

// Work is the work fields of a task with the image or toolchain and the
// platform in effect: what the work hash covers.
type Work struct {
	Run         []string          `json:"run"`
	Inputs      []Input           `json:"inputs,omitempty"`
	Uses        []Use             `json:"uses,omitempty"`
	Outputs     []Output          `json:"outputs,omitempty"`
	TestReports []TestReport      `json:"testReports,omitempty"`
	Services    []Service         `json:"services,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Image       string            `json:"image,omitempty"`
	Toolchain   string            `json:"toolchain,omitempty"`
	Platform    string            `json:"platform,omitempty"`
	Hermetic    bool              `json:"hermetic"`
}

// ResolveEnv returns the effective (image, toolchain) digests for a task or
// family on platform: own overrides win, then the matching file platform
// profile in f.Platforms[platform], then the file's top-level defaults.
func (f *File) ResolveEnv(platform, ownImage, ownToolchain string) (image, toolchain string) {
	if ownImage != "" {
		return ownImage, ""
	}
	if ownToolchain != "" {
		return "", ownToolchain
	}
	if platform != "" {
		if prof, ok := f.Platforms[platform]; ok {
			if prof.Image != "" || prof.Toolchain != "" {
				return prof.Image, prof.Toolchain
			}
		}
	}
	return f.Image, f.Toolchain
}

// ImageOf is the image the task named name runs from: its own, empty when it
// names a toolchain, else its platform profile's image, else the file's default.
func (f *File) ImageOf(name string) string {
	t := f.Tasks[name]
	img, _ := f.ResolveEnv(f.PlatformOf(name), t.Image, t.Toolchain)
	return img
}

// ToolchainOf is the toolchain digest the task named name runs with: its own,
// empty when it names an image, else its platform profile's toolchain, else
// the file's default.
func (f *File) ToolchainOf(name string) string {
	t := f.Tasks[name]
	_, tc := f.ResolveEnv(f.PlatformOf(name), t.Image, t.Toolchain)
	return tc
}

// PlatformOf is the platform the task named name runs on: its own, or the
// file's.
func (f *File) PlatformOf(name string) string {
	if platform := f.Tasks[name].Platform; platform != "" {
		return platform
	}
	return f.Platform
}

// ImageOfFamily is the image the task family named name runs from: its own,
// empty when it names a toolchain, else its platform profile's image, else the
// file's default.
func (f *File) ImageOfFamily(name string) string {
	fam := f.Families[name]
	img, _ := f.ResolveEnv(f.PlatformOfFamily(name), fam.Image, fam.Toolchain)
	return img
}

// ToolchainOfFamily is the toolchain digest the task family named name runs
// with: its own, empty when it names an image, else its platform profile's
// toolchain, else the file's default.
func (f *File) ToolchainOfFamily(name string) string {
	fam := f.Families[name]
	_, tc := f.ResolveEnv(f.PlatformOfFamily(name), fam.Image, fam.Toolchain)
	return tc
}

// PlatformOfFamily is the platform the task family named name runs on: its
// own, or the file's.
func (f *File) PlatformOfFamily(name string) string {
	if platform := f.Families[name].Platform; platform != "" {
		return platform
	}
	return f.Platform
}

// Work returns the work fields of the task named name.
func (f *File) Work(name string) Work {
	task := f.Tasks[name]
	return Work{
		Run:         task.Run,
		Inputs:      task.Inputs,
		Uses:        task.Uses,
		Outputs:     task.Outputs,
		TestReports: task.TestReports,
		Services:    task.Services,
		Env:         task.Env,
		Image:       f.ImageOf(name),
		Toolchain:   f.ToolchainOf(name),
		Platform:    f.PlatformOf(name),
		Hermetic:    task.Hermetic,
	}
}

// WorkHash is the hex SHA-256 of the task's work fields in canonical JSON.
// After and every section are outside it, so a change to when a task runs
// or to what a forge reads of it changes no key.
func (f *File) WorkHash(name string) (string, error) {
	if _, ok := f.Tasks[name]; !ok {
		return "", fmt.Errorf("task file has no task %q", name)
	}
	data, err := Canonical(f.Work(name))
	if err != nil {
		return "", fmt.Errorf("task %s: %w", name, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// Names returns the tasks' names, sorted.
func (f *File) Names() []string {
	names := make([]string, 0, len(f.Tasks))
	for name := range f.Tasks {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// FamilyNames returns the families' names, sorted.
func (f *File) FamilyNames() []string {
	names := make([]string, 0, len(f.Families))
	for name := range f.Families {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Encode writes the file as it is committed: keys sorted, a two-space
// indent and a trailing newline. The same file gives the same bytes on
// every machine.
func (f *File) Encode() ([]byte, error) {
	return indented(f)
}

// Decode reads a task file. It refuses a version newer than FileVersion
// and a field this version does not know, and names it: a file a newer
// compiler wrote says more than this reader would act on.
func Decode(data []byte) (*File, error) {
	if err := checkVersion(data, "task file", FileVersion); err != nil {
		return nil, err
	}
	var f File
	if err := strict(data, &f); err != nil {
		return nil, fmt.Errorf("task file: %w", err)
	}
	if f.Version == 1 {
		if f.Toolchain != "" {
			return nil, fmt.Errorf("task file: version 1 does not support toolchain; use version %d", FileVersion)
		}
		if len(f.Platforms) > 0 {
			return nil, fmt.Errorf("task file: version 1 does not support platforms; use version %d", FileVersion)
		}
		if f.Families != nil {
			return nil, fmt.Errorf("task file: version 1 does not support families; use version %d", FileVersion)
		}
		for _, name := range f.Names() {
			task := f.Tasks[name]
			if task.Toolchain != "" {
				return nil, fmt.Errorf("task file: version 1 does not support toolchain on task %q; use version %d", name, FileVersion)
			}
			if len(task.Platforms) > 0 {
				return nil, fmt.Errorf("task file: version 1 does not support platforms on task %q; use version %d", name, FileVersion)
			}
			if len(task.TestReports) > 0 {
				return nil, fmt.Errorf("task file: version 1 does not support testReports on task %q; use version %d", name, FileVersion)
			}
			for _, out := range task.Outputs {
				if out.KeyBy != "" {
					return nil, fmt.Errorf("task file: version 1 does not support keyBy on task %q output %q; use version %d", name, out.Name, FileVersion)
				}
			}
			for _, u := range task.Uses {
				if u.Family != "" || u.By != "" || u.Optional || u.Platform != "" {
					return nil, fmt.Errorf("task file: version 1 does not support family or platform uses on task %q; use version %d", name, FileVersion)
				}
			}
		}
	}
	if f.Image != "" && f.Toolchain != "" {
		return nil, fmt.Errorf("task file: sets both image and toolchain; name one")
	}
	plats := make([]string, 0, len(f.Platforms))
	for plat := range f.Platforms {
		plats = append(plats, plat)
	}
	sort.Strings(plats)
	for _, plat := range plats {
		prof := f.Platforms[plat]
		if prof.Image != "" && prof.Toolchain != "" {
			return nil, fmt.Errorf("task file: platforms[%q] sets both image and toolchain; name one", plat)
		}
	}
	for _, name := range f.Names() {
		t := f.Tasks[name]
		if t.Image != "" && t.Toolchain != "" {
			return nil, fmt.Errorf("task file: task %q sets both image and toolchain; name one", name)
		}
		if t.Platform != "" && len(t.Platforms) > 0 {
			return nil, fmt.Errorf("task file: task %q sets both platform and platforms; name one", name)
		}
	}
	for _, name := range f.FamilyNames() {
		fam := f.Families[name]
		if fam.Image != "" && fam.Toolchain != "" {
			return nil, fmt.Errorf("task file: family %q sets both image and toolchain; name one", name)
		}
		if fam.Platform != "" && len(fam.Platforms) > 0 {
			return nil, fmt.Errorf("task file: family %q sets both platform and platforms; name one", name)
		}
	}
	if err := validate(fileSchema, data); err != nil {
		return nil, fmt.Errorf("task file: %w", err)
	}
	return &f, nil
}

// Plan is what `tasks plan` prints for a commit: each task with its work
// hash, its key and its edges, in an order that runs every task after the
// tasks it uses or follows.
type Plan struct {
	// Version is PlanVersion.
	Version int `json:"version"`

	// KeyVersion names the key definition and the repository's object
	// format, as `4:sha1`. Keys of two key versions never compare equal.
	KeyVersion string `json:"keyVersion"`

	// Commit is the commit the plan is for. Base is the commit it lands
	// on, when the plan was asked for one.
	Commit string `json:"commit"`
	Base   string `json:"base,omitempty"`

	// Order lists the tasks' names so that each comes after the tasks it
	// uses and the tasks it follows.
	Order []string `json:"order"`

	// Tasks are the planned tasks by name.
	Tasks map[string]PlanTask `json:"tasks"`

	// Sections is the file's sections, as the file holds them.
	Sections map[string]json.RawMessage `json:"sections,omitempty"`
}

// Await names an upstream output whose content digest or completed key
// enters a pending task's key when the runner calls CompleteKey.
type Await struct {
	Task   string `json:"task"`
	Output string `json:"output"`
	By     string `json:"by"`
}

// PlanTask is one task of a plan.
type PlanTask struct {
	// WorkHash is the hash of the task's work fields at the commit.
	// BaseWorkHash is the hash at the base, when the plan has a base and
	// the two differ; the key then covers both, and the inputs of both.
	WorkHash     string `json:"workHash"`
	BaseWorkHash string `json:"baseWorkHash,omitempty"`

	// Key is the input key for a ready hermetic task, or nil for a task
	// that is not hermetic or is pending (when PreKey is set).
	Key *string `json:"key,omitempty"`

	// PreKey is the partial input key for a pending hermetic task awaiting
	// upstream outputs. When non-nil, Key must be nil and Awaits must be
	// non-empty.
	PreKey *string `json:"preKey,omitempty"`

	// Awaits lists the upstream outputs needed to complete PreKey.
	Awaits []Await `json:"awaits,omitempty"`

	// Inputs are the digests of the task's inputs, in the task's order.
	Inputs []PlanInput `json:"inputs,omitempty"`

	// Uses and After are the task's edges, as the file holds them.
	Uses  []Use    `json:"uses,omitempty"`
	After []string `json:"after,omitempty"`

	// Family, Unit, UnitDir, UnitFile, Run, Env, and Outputs are populated
	// on tasks expanded from a task family (#936), and omitted on regular
	// single-platform hand-written tasks. SourceTask, Platform, Image, and
	// Toolchain are populated on tasks expanded from multi-platform tasks or
	// families (#1142).
	Family      string            `json:"family,omitempty"`
	Unit        string            `json:"unit,omitempty"`
	UnitDir     string            `json:"unitDir,omitempty"`
	UnitFile    string            `json:"unitFile,omitempty"`
	SourceTask  string            `json:"sourceTask,omitempty"`
	Platform    string            `json:"platform,omitempty"`
	Image       string            `json:"image,omitempty"`
	Toolchain   string            `json:"toolchain,omitempty"`
	Run         []string          `json:"run,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Outputs     []Output          `json:"outputs,omitempty"`
	TestReports []TestReport      `json:"testReports,omitempty"`

	// Sections is the task's part of each section.
	Sections map[string]json.RawMessage `json:"sections,omitempty"`
}

// MarshalJSON encodes a planned task in one of three mutually exclusive
// shapes: ready hermetic (key set), pending hermetic (preKey and awaits
// set, key omitted), or non-hermetic (key is null).
func (t PlanTask) MarshalJSON() ([]byte, error) {
	if (t.Family == "") != (t.Unit == "") {
		return nil, fmt.Errorf("plan task must set both family and unit or neither")
	}
	type alias PlanTask
	switch {
	case t.Key != nil && t.PreKey != nil:
		return nil, fmt.Errorf("plan task cannot set both key and preKey")
	case t.PreKey != nil:
		if len(t.Awaits) == 0 {
			return nil, fmt.Errorf("plan task with preKey must have non-empty awaits")
		}
		return json.Marshal(alias(t))
	default:
		if len(t.Awaits) > 0 {
			return nil, fmt.Errorf("plan task without preKey cannot have awaits")
		}
		return json.Marshal(struct {
			alias
			Key *string `json:"key"`
		}{
			alias: alias(t),
			Key:   t.Key,
		})
	}
}

// PlanInput is one resolved input: the digest of the tracked files it
// matched, and how many.
type PlanInput struct {
	Kind   string `json:"kind"`
	Digest string `json:"digest"`
	Files  int    `json:"files"`
}

// Encode writes the plan with its keys sorted, a two-space indent and a
// trailing newline.
func (p *Plan) Encode() ([]byte, error) {
	return indented(p)
}

// DecodePlan reads a plan, with Decode's refusals.
func DecodePlan(data []byte) (*Plan, error) {
	if err := checkVersion(data, "plan", PlanVersion); err != nil {
		return nil, err
	}
	var p Plan
	if err := strict(data, &p); err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}
	names := make([]string, 0, len(p.Tasks))
	for name := range p.Tasks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		task := p.Tasks[name]
		if task.Image != "" && task.Toolchain != "" {
			return nil, fmt.Errorf("plan: task %q sets both image and toolchain; name one", name)
		}
		if p.Version == 1 {
			if task.PreKey != nil || len(task.Awaits) > 0 {
				return nil, fmt.Errorf("plan: version 1 does not support preKey or awaits on task %q; use version %d", name, PlanVersion)
			}
			if task.Family != "" || task.Unit != "" || task.UnitDir != "" || task.UnitFile != "" ||
				task.SourceTask != "" || task.Platform != "" || task.Image != "" || task.Toolchain != "" ||
				task.Run != nil || task.Env != nil || task.Outputs != nil || task.TestReports != nil {
				return nil, fmt.Errorf("plan: version 1 does not support expanded task fields on task %q; use version %d", name, PlanVersion)
			}
		}
	}
	if err := validate(planSchema, data); err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}
	return &p, nil
}

// Canonical encodes v as canonical JSON: object keys sorted, no space
// between tokens, no HTML escaping, numbers as written. It is what the
// work hash is taken over.
func Canonical(v any) ([]byte, error) {
	generic, err := normal(v)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(generic); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// normal turns v into maps, lists and scalars, so that encoding it sorts
// every object's keys, a struct's and a raw message's alike.
func normal(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	return generic, nil
}

func indented(v any) ([]byte, error) {
	generic, err := normal(v)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(generic); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// strict decodes data into v and refuses a field v does not hold.
func strict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return fmt.Errorf("more than one JSON value")
	}
	return nil
}

// checkVersion refuses a document with no version, or a newer one than
// this package reads.
func checkVersion(data []byte, what string, newest int) error {
	var head struct {
		Version *int `json:"version"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	switch {
	case head.Version == nil:
		return fmt.Errorf("%s has no version", what)
	case *head.Version > newest:
		return fmt.Errorf("%s has version %d, and this reader reads up to version %d: update the reader before the file", what, *head.Version, newest)
	case *head.Version < 1:
		return fmt.Errorf("%s has version %d; versions start at 1", what, *head.Version)
	}
	return nil
}
