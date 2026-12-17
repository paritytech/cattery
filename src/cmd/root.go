package cmd

import (
	"cattery/agent"
	"cattery/lib/version"
	"fmt"
	"github.com/spf13/cobra"
	"os"
)

var configPath string

var rootCmd = &cobra.Command{
	Use:   "cattery",
	Short: "Github self-hosted runners scheduler",
}

func init() {
	rootCmd.Version = version.Get()

	rootCmd.AddCommand(agentCmd)
	rootCmd.AddCommand(serverCmd)

	serverCmd.PersistentFlags().StringVarP(&configPath, "config-path", "c", "", "Path to the config file")

	agentCmd.Flags().StringVarP(
		&agent.RunnerFolder,
		"runner-folder",
		"r",
		"",
		"Path to the folder containing the runner distribution",
	)
	agentCmd.MarkFlagRequired("runner-folder")

	agentCmd.Flags().StringVarP(
		&agent.CatteryServerUrl,
		"server-url",
		"s",
		"http://localhost:5137",
		"URL of the Cattery server",
	)
	agentCmd.MarkFlagRequired("server-url")

	agentCmd.Flags().StringVarP(
		&agent.Id,
		"agent-id",
		"i",
		"",
		"ID of the agent",
	)
	agentCmd.MarkFlagRequired("agent-id")

	agentCmd.Flags().StringVarP(
		&agent.Token,
		"token",
		"t",
		"",
		"Agent token the server issued for this tray",
	)
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
