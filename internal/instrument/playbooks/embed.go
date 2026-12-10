// Package playbooks embeds the full-tier playbooks: one Markdown file per
// framework plus _common.md, the Bronto export rules every playbook
// assumes. The same files are meant to be published as the
// bronto-instrument agent skill.
package playbooks

import (
	"embed"
	"fmt"
	"sort"
	"strings"
)

//go:embed *.md
var files embed.FS

// CommonName is the playbook every other one builds on.
const CommonName = "_common"

// Get returns the playbook called name (without .md).
func Get(name string) (string, error) {
	b, err := files.ReadFile(name + ".md")
	if err != nil {
		return "", fmt.Errorf("no playbook %q", name)
	}
	return string(b), nil
}

// Names lists the framework playbooks, without _common.
func Names() []string {
	entries, _ := files.ReadDir(".")
	var out []string
	for _, e := range entries {
		n := strings.TrimSuffix(e.Name(), ".md")
		if n != CommonName {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}
