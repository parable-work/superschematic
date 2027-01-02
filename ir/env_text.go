package ir

import "encoding/json"

// EnvText converts a literal to environment text. A string is already
// text, and other literals use their JSON spelling. Keep graph references
// intact so the provisioner can resolve them at deploy time.
func EnvText(value any) (any, error) {
	switch value.(type) {
	case string, Parameter, Output, Concat, Config:
		return value, nil
	}
	raw, err := json.Marshal(value)
	return string(raw), err
}
