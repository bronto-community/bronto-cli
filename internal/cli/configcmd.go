package cli

import (
	"fmt"
	"sort"

	"github.com/spf13/cobra"

	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/config"
)

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Show and change bronto configuration",
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "List all config values and where each one comes from",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, err := newApp(cmd, appOptions{lenientConfig: true, allowNewProfile: true, offline: true})
			if err != nil {
				return err
			}
			vals := app.Config.Values()
			keys := make([]string, 0, len(vals))
			for k := range vals {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			rows := make([]map[string]any, 0, len(keys))
			for _, k := range keys {
				v := vals[k]
				val := v.Val
				if k == "api_key" && val != "" {
					val = maskSecret(val) // never print full secrets
				}
				val = config.RedactURLString(val) // a password in a URL's userinfo
				rows = append(rows, map[string]any{"key": k, "value": val, "source": string(v.Source)})
			}
			p, err := app.Printer(false)
			if err != nil {
				return err
			}
			return p.PrintRows([]string{"key", "value", "source"}, rows)
		},
	}

	get := &cobra.Command{
		Use:               "get <key>",
		Short:             "Print one config value",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeConfigKeys,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd, appOptions{lenientConfig: true, allowNewProfile: true, offline: true})
			if err != nil {
				return err
			}
			v, ok := app.Config.Get(args[0])
			if !ok {
				return clierr.New("config_unknown_key", fmt.Sprintf("no value for %q", args[0]))
			}
			val := v.Val
			if args[0] == "api_key" && val != "" {
				val = maskSecret(val) // never print the full secret; use 'bronto auth token' for scripting
			}
			val = config.RedactURLString(val) // a password in a URL's userinfo
			_, _ = fmt.Fprintln(app.Stdout, val)
			return nil
		},
	}

	set := &cobra.Command{
		Use:               "set <key> <value>",
		Short:             "Save a config value to the user config file",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeConfigKeys,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd, appOptions{lenientConfig: true, allowNewProfile: true, offline: true})
			if err != nil {
				return err
			}
			dir, err := configDir()
			if err != nil {
				return err
			}
			if err := config.SetUserValue(dir, app.Config.Profile(), args[0], args[1]); err != nil {
				return err
			}
			app.Notef("Set %s in profile %q\n", args[0], profileOrDefault(app.Config.Profile()))
			return nil
		},
	}

	cmd.AddCommand(list, get, set)
	return cmd
}

func profileOrDefault(p string) string {
	if p == "" {
		return "default"
	}
	return p
}
