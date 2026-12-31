package cli

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/7c/gopm/internal/config"
	"github.com/7c/gopm/internal/protocol"
	"github.com/spf13/cobra"
)

// sampleConfigJSON is a ready-to-edit gopm.config.json illustrating every
// supported section, including both Telegraf and VictoriaMetrics telemetry.
const sampleConfigJSON = `{
  "logs": {
    "directory": "~/.gopm/logs",
    "max_size": "100M",
    "max_files": 3
  },
  "snapshots": {
    "directory": "~/.gopm/snapshots",
    "retention_days": 30
  },
  "mcpserver": {
    "device": ["127.0.0.1"],
    "port": 18999,
    "uri": "/mcp",
    "token": ""
  },
  "telemetry": {
    "telegraf": {
      "udp": "127.0.0.1:8094",
      "measurement": "gopm"
    },
    "victoriametrics": {
      "url": "https://vm.example.com/write",
      "username": "",
      "password": "",
      "measurement": "gopm"
    }
  }
}`

var configShowSecrets bool

var configCmd = &cobra.Command{
	Use:   "config",
	Short: "Inspect, print, or validate gopm.config.json",
	Long: `Manage and inspect GoPM daemon configuration (gopm.config.json).

Running 'gopm config' or 'gopm config print' loads the active configuration
(honoring --config, ~/.gopm/gopm.config.json, /etc/gopm.config.json, and
built-in defaults) and prints the fully rendered JSON.

Subcommands:
  print      Print the fully rendered active configuration as JSON (default)
  sample     Print a sample gopm.config.json template with all sections
  validate   Parse and validate the configuration file

Secrets (tokens, passwords) are redacted by default; pass --show-secrets to include them.`,
	Args: cobra.NoArgs,
	Run:  runConfigPrint,
}

var configPrintCmd = &cobra.Command{
	Use:   "print",
	Short: "Print the fully rendered gopm configuration as JSON",
	Args:  cobra.NoArgs,
	Run:   runConfigPrint,
}

var configSampleCmd = &cobra.Command{
	Use:     "sample",
	Aliases: []string{"new"},
	Short:   "Print a sample gopm.config.json with all sections",
	Args:    cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Println(sampleConfigJSON)
	},
}

var configValidateCmd = &cobra.Command{
	Use:   "validate",
	Short: "Validate gopm.config.json and report any warnings",
	Args:  cobra.NoArgs,
	Run:   runConfigValidate,
}

func init() {
	configCmd.Flags().BoolVar(&configShowSecrets, "show-secrets", false, "include unredacted secrets (tokens, passwords) in rendered config output")
	configPrintCmd.Flags().BoolVar(&configShowSecrets, "show-secrets", false, "include unredacted secrets (tokens, passwords) in rendered config output")
	configCmd.AddCommand(configPrintCmd, configSampleCmd, configValidateCmd)
}

func runConfigPrint(cmd *cobra.Command, args []string) {
	home := protocol.GopmHome()
	result, err := config.Load(home, configFlag)
	if err != nil {
		exitError(err.Error())
	}
	resolved, warnings, err := config.Resolve(result.Config, home)
	if err != nil {
		exitError(err.Error())
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "WARNING: %s\n", w)
	}

	rendered := resolved.Render(configShowSecrets)
	data, err := json.MarshalIndent(rendered, "", "  ")
	if err != nil {
		exitError(fmt.Sprintf("failed to render config: %v", err))
	}
	fmt.Println(string(data))
}

func runConfigValidate(cmd *cobra.Command, args []string) {
	home := protocol.GopmHome()
	result, err := config.Load(home, configFlag)
	if err != nil {
		exitError(err.Error())
	}
	_, warnings, err := config.Resolve(result.Config, home)
	if err != nil {
		exitError(err.Error())
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "WARNING: %s\n", w)
	}
	if jsonOutput {
		out := map[string]interface{}{
			"valid":       true,
			"config_file": result.Path,
			"source":      result.Source,
			"warnings":    warnings,
		}
		if warnings == nil {
			out["warnings"] = []string{}
		}
		data, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(data))
		return
	}
	if result.Path != "" {
		fmt.Printf("Configuration valid: %s (%s)\n", result.Path, result.Source)
	} else {
		fmt.Println("Configuration valid (using defaults, no config file found)")
	}
}
