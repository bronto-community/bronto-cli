package cli

import "github.com/spf13/cobra"

// Command group IDs for the top-level commands in 'bronto --help'.
const (
	groupSearch    = "search"
	groupResources = "resources"
	groupIntegr    = "integrations"
	groupSetup     = "setup"
	groupOther     = "other"
)

// topLevelGroup maps each visible top-level command to its help group.
// Cobra lists a command without a GroupID under "Additional Commands", so
// a new top-level command must be added here; TestTopLevelCommandsHaveGroups
// fails otherwise.
var topLevelGroup = map[string]string{
	// Search and explore
	"search": groupSearch, "tail": groupSearch, "traces": groupSearch,
	"fields": groupSearch, "context": groupSearch, "repl": groupSearch,
	"ask": groupSearch, "query": groupSearch, "usage": groupSearch,

	// Resources
	"datasets": groupResources, "monitors": groupResources,
	"dashboards": groupResources, "widgets": groupResources,
	"saved-searches": groupResources, "log-views": groupResources,
	"collections": groupResources, "parsers": groupResources,
	"exports": groupResources, "forward-configs": groupResources,
	"encryption-keys": groupResources, "limits": groupResources,
	"tags": groupResources, "org": groupResources, "users": groupResources,
	"groups": groupResources, "roles": groupResources,
	"permissions": groupResources, "policies": groupResources,
	"access": groupResources, "api-keys": groupResources,
	"sso": groupResources, "metrics": groupResources,

	// Integrations
	"providers": groupIntegr, "slack": groupIntegr, "webhooks": groupIntegr,

	// Credentials and setup
	"auth": groupSetup, "login": groupSetup, "config": groupSetup,
	"setup": groupSetup,
	"mcp":   groupSetup, "ping": groupSetup,

	// Other
	"api": groupOther, "plugins": groupOther, "send": groupOther, "version": groupOther,
}

// applyHelpGroups registers the help groups on root and assigns every
// top-level command to one. Commands missing from topLevelGroup stay
// ungrouped (and are caught by the test).
func applyHelpGroups(root *cobra.Command) {
	root.AddGroup(
		&cobra.Group{ID: groupSearch, Title: "Search and explore:"},
		&cobra.Group{ID: groupResources, Title: "Resources:"},
		&cobra.Group{ID: groupIntegr, Title: "Integrations:"},
		&cobra.Group{ID: groupSetup, Title: "Credentials and setup:"},
		&cobra.Group{ID: groupOther, Title: "Other:"},
	)
	root.SetHelpCommandGroupID(groupOther)
	root.SetCompletionCommandGroupID(groupOther)
	for _, c := range root.Commands() {
		if id, ok := topLevelGroup[c.Name()]; ok {
			c.GroupID = id
		}
	}
}
