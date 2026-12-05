package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeTempModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	goMod := "module example.com/mapwalktest\n\ngo 1.24\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	return dir
}

func TestCheckModuleFlagsViolations(t *testing.T) {
	dir := writeTempModule(t, map[string]string{
		"bad/bad.go": `package bad

import (
	"errors"
	"fmt"
	"maps"
)

func FirstError(m map[string]int) error {
	for k, v := range m {
		if v < 0 {
			return fmt.Errorf("bad %s", k)
		}
	}
	return nil
}

func PickValue(m map[string]string) string {
	for _, v := range m {
		if v != "" {
			return v
		}
	}
	return ""
}

func BreakSelect(m map[string]int) string {
	var chosen string
	for k, v := range m {
		if v > 10 {
			chosen = k
			break
		}
	}
	return chosen
}

func LabeledBreak(m map[string][]int) string {
	var chosen string
outer:
	for k, list := range m {
		for _, n := range list {
			if n > 0 {
				chosen = k
				break outer
			}
		}
	}
	return chosen
}

func EarlyGoto(m map[string]int) int {
	var got int
	for _, v := range m {
		if v > 0 {
			got = v
			goto done
		}
	}
done:
	return got
}

func BareReturn(m map[string]int) (err error) {
	for k, v := range m {
		if v < 0 {
			err = fmt.Errorf("neg %s", k)
			return
		}
	}
	return nil
}

func UnorderedIteratorEarlyExit(m map[string]int) error {
	for k := range maps.Keys(m) {
		if k == "bad" {
			return fmt.Errorf("bad key %s", k)
		}
	}
	return nil
}

func runHelper(fn func() error) error { return fn() }

func ClosureInIfInit(m map[string]int) error {
	if err := runHelper(func() error {
		for k, v := range m {
			if v < 0 {
				return fmt.Errorf("bad %s", k)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

func MutationBeforeReturn(m map[string]int, out map[string]int) error {
	for k, v := range m {
		out[k] = v
		if v < 0 {
			return errors.New("negative")
		}
	}
	return nil
}

func UnsortedAppend(m map[string]int) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func UnsortedBucketAppend(m map[string]string) map[string][]string {
	byVal := map[string][]string{}
	for k, v := range m {
		byVal[v] = append(byVal[v], k)
	}
	return byVal
}

func UnorderedIteratorAppend(m map[string]string) []string {
	var out []string
	for v := range maps.Values(m) {
		out = append(out, v)
	}
	return out
}
`,
	})

	findings, err := CheckModule(dir, []string{"./..."}, Config{
		CheckEarlyExit:      true,
		CheckUnsortedAppend: true,
		RootDir:             dir,
	})
	if err != nil {
		t.Fatalf("CheckModule: %v", err)
	}

	got := make(map[string]string, len(findings))
	for _, f := range findings {
		got[f.FuncName] = f.Kind
	}

	want := map[string]string{
		"FirstError":                 "early-exit",
		"PickValue":                  "early-exit",
		"BreakSelect":                "early-exit",
		"LabeledBreak":               "early-exit",
		"EarlyGoto":                  "early-exit",
		"BareReturn":                 "early-exit",
		"UnorderedIteratorEarlyExit": "early-exit",
		"ClosureInIfInit(func)":      "early-exit",
		"MutationBeforeReturn":       "early-exit",
		"UnsortedAppend":             "unsorted-append",
		"UnsortedBucketAppend":       "unsorted-append",
		"UnorderedIteratorAppend":    "unsorted-append",
	}

	for fn, wantKind := range want {
		gotKind, ok := got[fn]
		if !ok {
			t.Errorf("expected finding for %s (%s), got none; all findings: %v", fn, wantKind, findings)
			continue
		}
		if gotKind != wantKind {
			t.Errorf("finding for %s: got kind %q, want %q", fn, gotKind, wantKind)
		}
	}
	if len(findings) != len(want) {
		t.Errorf("got %d findings, want %d:\n%v", len(findings), len(want), findings)
	}
}

func TestCheckModuleAllowsSafePatterns(t *testing.T) {
	dir := writeTempModule(t, map[string]string{
		"good/good.go": `package good

import (
	"fmt"
	"maps"
	"slices"
	"sort"
)

func SortedKeysEarlyExit(m map[string]int) error {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if m[k] < 0 {
			return fmt.Errorf("bad %s", k)
		}
	}
	return nil
}

func CollectAndSortStrings(m map[string]int) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func CollectAndSlicesSort(m map[string]int) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func SortInsideLoop(m map[string]string) []string {
	var out []string
	for _, v := range m {
		out = append(out, v)
		slices.Sort(out)
	}
	return out
}

func sortViaHelper(items []string) {
	slices.Sort(items)
}

func CollectAndHelperSort(m map[string]int) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sortViaHelper(keys)
	return keys
}

func PureBoolPredicate(m map[string]int) bool {
	for _, v := range m {
		if v > 0 {
			return true
		}
	}
	return false
}

func PureBoolNilErrorPredicate(m map[string]int) (bool, error) {
	for _, v := range m {
		if v > 0 {
			return true, nil
		}
	}
	return false, nil
}

func PureBoolBreakPredicate(m map[string]int) bool {
	found := false
	for _, v := range m {
		if v > 0 {
			found = true
			break
		}
	}
	return found
}

func SideEffectFreeOuterReturn(m map[string]int, outer string) string {
	for _, v := range m {
		if v > 0 {
			return outer
		}
	}
	return ""
}

func InnerSwitchAndLoopBreak(m map[string][]int) int {
	total := 0
	for _, list := range m {
		switch len(list) {
		case 0:
			break
		default:
			for _, n := range list {
				if n < 0 {
					break
				}
				total += n
			}
		}
	}
	return total
}

func SingleEntryIfGuard(m map[string]int) int {
	if len(m) == 1 {
		for _, v := range m {
			return v
		}
	}
	return 0
}

func SingleEntryEarlyGuard(m map[string]int) int {
	if len(m) != 1 {
		return 0
	}
	for _, v := range m {
		return v
	}
	return 0
}

type doc struct {
	a map[string]int
	b map[string]int
}

func MultiMapSumGuard(d *doc) int {
	total := len(d.a) + len(d.b)
	if total != 1 {
		return 0
	}
	for _, v := range d.a {
		return v
	}
	for _, v := range d.b {
		return v
	}
	return 0
}

func FreshSliceClone(m map[string][]string) map[string][]string {
	out := make(map[string][]string, len(m))
	for k, vals := range m {
		out[k] = append([]string(nil), vals...)
	}
	return out
}

type row struct {
	name string
	vals []int
}

func LoopLocalStructFieldAppend(m map[string][]int) []row {
	var rows []row
	for k, list := range m {
		r := row{name: k}
		for _, n := range list {
			r.vals = append(r.vals, n)
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].name < rows[j].name })
	return rows
}

func PerKeyBucketAppend(m map[string][]int) map[string][]int {
	out := map[string][]int{}
	for k, list := range m {
		for _, n := range list {
			out[k] = append(out[k], n)
		}
	}
	return out
}

func ClosureSortedInOuterFunc(m map[string]int) []string {
	var out []string
	collect := func(src map[string]int) {
		for k := range src {
			out = append(out, k)
		}
	}
	collect(m)
	slices.Sort(out)
	return out
}

func ExplicitAllowDirective(m map[string]int) int {
	// mapwalkcheck:allow caller guarantees deterministic single key
	for _, v := range m {
		return v
	}
	return 0
}
`,
		"good/good_test.go": `package good

import "fmt"

// Test files are ignored by mapwalkcheck.
func helperInTest(m map[string]int) error {
	for k := range m {
		return fmt.Errorf("ignored in test: %s", k)
	}
	return nil
}
`,
		"good/generated.go": `// Code generated by tool. DO NOT EDIT.

package good

import "fmt"

func GeneratedIgnored(m map[string]int) error {
	for k := range m {
		return fmt.Errorf("ignored in generated: %s", k)
	}
	return nil
}
`,
		"testdata/ignored/ignored.go": `package ignored

import "fmt"

func IgnoredInTestdata(m map[string]int) error {
	for k := range m {
		return fmt.Errorf("ignored in testdata: %s", k)
	}
	return nil
}
`,
	})

	findings, err := CheckModule(dir, []string{"./..."}, Config{
		CheckEarlyExit:      true,
		CheckUnsortedAppend: true,
		RootDir:             dir,
	})
	if err != nil {
		t.Fatalf("CheckModule: %v", err)
	}
	if len(findings) != 0 {
		var lines []string
		for _, f := range findings {
			lines = append(lines, f.String())
		}
		slices.Sort(lines)
		t.Fatalf("expected 0 findings for safe patterns, got %d:\n%s", len(findings), strings.Join(lines, "\n"))
	}
}
