package instrument

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Compose file patching. bronto setup compose adds its services to the
// user's own compose file, so a plain docker compose up runs them. The file
// is edited as text at positions found with yaml.v3's node API: everything
// outside the inserted lines (comments, blank lines, quoting, key order,
// indentation) stays byte for byte. Re-running replaces the services it
// added before, found by name or by the marker comment on their key (so a
// sidecar for a service that is gone, or the shared OBI after switching to
// sidecars, goes away).

// composeMarker is the line comment on each service key the patch adds.
const composeMarker = "# added by bronto setup compose"

// composeService is one service to add, as an ordered mapping.
type composeService struct {
	name string
	body m
}

// PatchCompose returns src with services added at the end of its services
// mapping. A service of the same name, or one an earlier patch added, is
// replaced; services named in remove are taken out. src must be a
// block-style compose file with a services mapping.
func patchCompose(src []byte, add []composeService, remove []string) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(src, &doc); err != nil {
		return "", fmt.Errorf("parse compose file: %w", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return "", errors.New("the compose file is not a YAML mapping")
	}
	root := doc.Content[0]
	if root.Style&yaml.FlowStyle != 0 {
		return "", errors.New("flow-style compose files ({...}) can't be patched; use block style")
	}
	var services *yaml.Node
	var nextRootLine int // 1-based line of the root key after services; 0 if none
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "services" {
			services = root.Content[i+1]
			if i+2 < len(root.Content) {
				nextRootLine = root.Content[i+2].Line
			}
			break
		}
	}
	if services == nil || services.Kind != yaml.MappingNode || len(services.Content) == 0 {
		return "", errors.New("the compose file has no services")
	}
	if services.Style&yaml.FlowStyle != 0 {
		return "", errors.New("a flow-style services mapping ({...}) can't be patched; use block style")
	}

	text := string(src)
	crlf := strings.Contains(text, "\r\n")
	if crlf {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	text = strings.TrimSuffix(text, "\n")
	lines := strings.Split(text, "\n")

	// The services block ends before the next root key and the comments
	// and blank lines right above it (they belong to that key), or at the
	// end of the file.
	end := len(lines) // 0-based exclusive end of the services block
	if nextRootLine > 0 {
		end = nextRootLine - 1
		for end > 0 && isCommentOrBlank(lines[end-1]) && !isIndented(lines[end-1]) {
			end--
		}
	}
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}

	indent := services.Content[0].Column - 1
	replace := map[string]bool{}
	for _, s := range add {
		replace[s.name] = true
	}
	for _, name := range remove {
		replace[name] = true
	}
	// Ranges (0-based, [start, stop)) of services this patch replaces.
	type span struct{ start, stop int }
	var drop []span
	keys := services.Content
	for i := 0; i+1 < len(keys); i += 2 {
		if !replace[keys[i].Value] && !strings.Contains(keys[i].LineComment, composeMarker) {
			continue
		}
		start, stop := keys[i].Line-1, end
		if i+2 < len(keys) {
			stop = keys[i+2].Line - 1
			for stop > start+1 && isCommentOrBlank(lines[stop-1]) {
				stop--
			}
		}
		drop = append(drop, span{start, stop})
	}

	var block []string
	for _, s := range add {
		body, err := encodeBody(s.body)
		if err != nil {
			return "", err
		}
		block = append(block, "", strings.Repeat(" ", indent)+s.name+": "+composeMarker)
		for _, l := range body {
			block = append(block, strings.Repeat(" ", indent+2)+l)
		}
	}

	// Insert first (it is below every dropped span), then drop bottom-up.
	out := append(append(append([]string{}, lines[:end]...), block...), lines[end:]...)
	sort.Slice(drop, func(a, b int) bool { return drop[a].start > drop[b].start })
	for _, d := range drop {
		start := d.start
		// Take the blank line above the dropped service with it.
		if start > 0 && strings.TrimSpace(out[start-1]) == "" {
			start--
		}
		out = append(out[:start], out[d.stop:]...)
	}
	result := strings.Join(out, "\n") + "\n"
	if crlf {
		result = strings.ReplaceAll(result, "\n", "\r\n")
	}
	// The result must still be a compose file with every added service.
	var check struct {
		Services map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(result), &check); err != nil {
		return "", fmt.Errorf("patched compose file is invalid: %w", err)
	}
	for _, s := range add {
		if _, ok := check.Services[s.name]; !ok {
			return "", fmt.Errorf("patched compose file lacks service %s", s.name)
		}
	}
	return result, nil
}

func encodeBody(body m) ([]string, error) {
	out, err := encode("", body)
	if err != nil {
		return nil, err
	}
	out = strings.TrimPrefix(out, "# \n")
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n"), nil
}

func isCommentOrBlank(l string) bool {
	t := strings.TrimSpace(l)
	return t == "" || strings.HasPrefix(t, "#")
}

func isIndented(l string) bool { return strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t") }
