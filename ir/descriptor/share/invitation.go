package share

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Check refuses an empty name of a table or a column that must have one, and
// a name that holds a NUL, which no quoting carries. Its error begins with
// the member's path.
func (i Invitation) Check() error {
	data, err := json.Marshal(i)
	if err != nil {
		return err
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	return checkNames("", value)
}

func checkNames(path string, value any) error {
	switch v := value.(type) {
	case string:
		if v == "" {
			return fmt.Errorf("%s is empty", path)
		}
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("%s holds a NUL", path)
		}
	case []any:
		for i, item := range v {
			if err := checkNames(fmt.Sprintf("%s.%d", path, i), item); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, member := range slices.Sorted(maps.Keys(v)) {
			if err := checkNames(path+"."+member, v[member]); err != nil {
				return err
			}
		}
	case nil:
		return fmt.Errorf("%s is empty", path)
	}
	return nil
}
