package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bronto-community/bronto-cli/internal/config"
	"github.com/bronto-community/bronto-cli/internal/output"
	"github.com/bronto-community/bronto-cli/internal/version"
)

// newVersionCmd implements `bronto version`. Deliberately does NOT go
// through NewApp: printing the version must work even with broken config
// or missing credentials, so only the output format flag is consulted.
func newVersionCmd() *cobra.Command {
	var verbose bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print version, commit, and build date",
		Long: "Print version, commit, and build date.\n\n" +
			"With --verbose it also prints the Go version, OS and architecture, the active " +
			"profile and region, the API URL and the config file: the details to include " +
			"in a bug report. A config that can't be read is reported, never an error.",
		Example: "  bronto version\n" +
			"  bronto version -o json\n" +
			"  bronto version --verbose",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			outFlag, _ := cmd.Flags().GetString("output")
			isTTY := stdoutIsTTY()
			format, err := output.DetectFormat(outFlag, isTTY, false)
			if err != nil {
				return err
			}
			doc := map[string]any{
				"version": version.Version,
				"commit":  version.Commit,
				"date":    version.Date,
			}
			var details versionDetails
			if verbose {
				details = collectVersionDetails(cmd)
				details.addTo(doc)
			}
			switch format {
			case output.FormatTable, output.FormatRaw:
				if !verbose {
					_, err = fmt.Fprintln(cmd.OutOrStdout(), version.String())
					return err
				}
				quiet, _ := cmd.Flags().GetBool("quiet")
				noColor, _ := cmd.Flags().GetBool("no-color")
				return writeVerboseVersion(cmd.OutOrStdout(), details.lines(),
					isTTY && !quiet, output.ColorEnabled(noColor, isTTY, os.Getenv))
			case output.FormatCSV:
				return output.NewPrinter(cmd.OutOrStdout(), format).PrintJSON(doc)
			default: // json / jsonl
				return json.NewEncoder(cmd.OutOrStdout()).Encode(doc)
			}
		},
	}
	cmd.Flags().BoolVar(&verbose, "verbose", false,
		"also print the Go version, platform, active profile, region, API URL and config file")
	return cmd
}

// versionDetails is what `version --verbose` adds to the version.
type versionDetails struct {
	Go, OS, Arch      string
	Profile, Region   string
	APIURL            string
	ConfigFile        string
	ConfigFileMissing bool
	ConfigErr         string // set when the config couldn't be loaded
}

// collectVersionDetails resolves the active profile, region and API URL the
// way other commands do (flags, env, project file, user config), but leniently
// and without touching stored credentials: version must never fail on config.
func collectVersionDetails(cmd *cobra.Command) versionDetails {
	d := versionDetails{Go: runtime.Version(), OS: runtime.GOOS, Arch: runtime.GOARCH}
	if dir, err := configDir(); err == nil {
		d.ConfigFile = filepath.Join(dir, "bronto", "config.toml")
		if _, err := os.Stat(d.ConfigFile); err != nil {
			d.ConfigFileMissing = true
		}
	}
	flags := map[string]string{}
	for name, key := range map[string]string{"profile": "profile", "region": "region", "base-url": "base_url"} {
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
			flags[key] = f.Value.String()
		}
	}
	cfg, err := config.Load(config.LoadOptions{Flags: flags, Lenient: true})
	if err != nil {
		d.ConfigErr = "can't be read; run 'bronto config list' for details"
		return d
	}
	d.Profile = profileOrDefault(cfg.Profile())
	if v, ok := cfg.Get("region"); ok {
		d.Region = v.Val
	}
	d.APIURL = config.RedactURLString(cfg.BaseURL())
	return d
}

func (d versionDetails) addTo(doc map[string]any) {
	doc["go"] = d.Go
	doc["os"] = d.OS
	doc["arch"] = d.Arch
	doc["config_file"] = d.ConfigFile
	doc["config_file_exists"] = !d.ConfigFileMissing && d.ConfigFile != ""
	if d.ConfigErr != "" {
		doc["config_error"] = d.ConfigErr
		return
	}
	doc["profile"] = d.Profile
	doc["region"] = d.Region
	doc["api_url"] = d.APIURL
}

// lines renders the details for people, one topic per line.
func (d versionDetails) lines() []string {
	out := []string{
		version.String(),
		fmt.Sprintf("%s %s/%s", d.Go, d.OS, d.Arch),
	}
	if d.ConfigErr != "" {
		out = append(out, "config "+d.ConfigErr)
	} else {
		out = append(out, fmt.Sprintf("profile %s · region %s · %s", d.Profile, d.Region, d.APIURL))
	}
	switch {
	case d.ConfigFile == "":
		out = append(out, "config file: no config directory")
	case d.ConfigFileMissing:
		out = append(out, "config file "+tildePath(d.ConfigFile)+" (not created yet)")
	default:
		out = append(out, "config file "+tildePath(d.ConfigFile))
	}
	return out
}

// tildePath shortens a path under the home directory to ~/...
func tildePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if rel, err := filepath.Rel(home, p); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.Join("~", rel)
	}
	return p
}

// mascotMini is the smallest mascot: hand-drawn, one color, no outline.
// Each cell is two stacked pixels drawn with half-blocks.
var mascotMini = []string{
	"    █▀",
	" ▄███",
	"▀ ▀ ▀",
}

// mascotMiniWidth is the mascot's width in cells plus the gap after it.
const mascotMiniWidth = 9

// writeVerboseVersion prints the detail lines, with the mascot to their
// left when mascot is set (a person is reading a terminal).
func writeVerboseVersion(w io.Writer, lines []string, mascot, color bool) error {
	var sb strings.Builder
	for i, l := range lines {
		if mascot {
			art := ""
			if i < len(mascotMini) {
				art = mascotMini[i]
			}
			pad := strings.Repeat(" ", mascotMiniWidth-len([]rune(art)))
			if color && art != "" {
				st := pickMascotStyle(true)
				art = "\x1b[38;" + st.colors['y'] + "m" + art + mascotReset
			}
			sb.WriteString(art + pad)
		}
		sb.WriteString(l + "\n")
	}
	_, err := io.WriteString(w, sb.String())
	return err
}
