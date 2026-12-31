package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/pelican/wings/internal/updater"
	"github.com/pelican/wings/system"
)

var updateArgs struct {
	repoOwner string
	repoName  string
	force     bool
}

func newSelfupdateCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "update",
		Short: "Update wings to the latest version",
		Run:   selfupdateCmdRun,
	}

	command.Flags().StringVar(&updateArgs.repoOwner, "repo-owner", updater.DefaultOwner, "GitHub repository owner")
	command.Flags().StringVar(&updateArgs.repoName, "repo-name", updater.DefaultRepo, "GitHub repository name")
	command.Flags().BoolVar(&updateArgs.force, "force", false, "Force update even if on latest version")

	return command
}

func selfupdateCmdRun(_ *cobra.Command, _ []string) {
	currentVersion := system.Version
	if currentVersion == "" {
		fmt.Println("Error: current version is not defined")
		return
	}

	if currentVersion == "develop" && !updateArgs.force {
		fmt.Println("Running in development mode. Use --force to override.")
		return
	}

	fmt.Printf("Current version: %s\n", currentVersion)

	ctx := context.Background()
	u, err := updater.New(updateArgs.repoOwner, updateArgs.repoName, os.Stdout)
	if err != nil {
		fmt.Printf("Update failed: %v\n", err)
		return
	}
	latest, err := u.Latest(ctx)
	if err != nil {
		fmt.Printf("Failed to fetch latest version: %v\n", err)
		return
	}

	if latest == "v"+currentVersion && !updateArgs.force {
		fmt.Printf("You are running the latest version: %s\n", currentVersion)
		return
	}

	fmt.Printf("Updating from %s to %s\n", currentVersion, latest)

	path, err := u.Download(ctx, latest)
	if err != nil {
		fmt.Printf("Update failed: %v\n", err)
		return
	}
	if err := u.Replace(path); err != nil {
		_ = os.Remove(path)
		fmt.Printf("Update failed: %v\n", err)
		return
	}

	fmt.Println("\nUpdate successful! Please restart the wings service (e.g., systemctl restart wings)")
}
