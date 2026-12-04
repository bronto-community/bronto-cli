//go:build windows

package cli

import (
	"errors"
	"fmt"
	"golang.org/x/sys/windows/registry"
)

func persistedOTelEnv() []otelFinding {
	const source = `HKCU\Environment`
	key, err := registry.OpenKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []otelFinding{{source, "user environment", "read error", err.Error(), "error"}}
	}
	defer func() { _ = key.Close() }()
	names, err := key.ReadValueNames(-1)
	if err != nil {
		return []otelFinding{{source, "user environment", "read error", err.Error(), "error"}}
	}
	env := map[string]string{}
	var out []otelFinding
	for _, name := range names {
		if !otelVariable(name) {
			continue
		}
		v, _, err := key.GetStringValue(name)
		if err != nil {
			out = append(out, otelFinding{source, "user environment", name, fmt.Sprint(err), "error"})
			continue
		}
		env[name] = v
	}
	return append(out, detectOTelEnv(source, "user environment", env)...)
}
