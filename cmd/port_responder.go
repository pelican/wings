package cmd

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/pelican/wings/internal/portcheck"
)

// newPortResponderCommand returns the command that Wings runs in a container
// while the Panel checks ports. It is not meant to be used by hand.
func newPortResponderCommand() *cobra.Command {
	var duration time.Duration
	command := &cobra.Command{
		Use:    portcheck.CommandName + " <port/protocol>...",
		Hidden: true,
		Args:   cobra.MinimumNArgs(1),
		Run: func(_ *cobra.Command, args []string) {
			ports := make([]portcheck.Port, len(args))
			for i, arg := range args {
				port, err := portcheck.ParsePort(arg)
				if err != nil {
					fmt.Println(err)
					os.Exit(1)
				}
				ports[i] = port
			}

			ctx, cancel := context.WithTimeout(context.Background(), duration)
			defer cancel()
			if err := portcheck.Respond(ctx, os.Getenv(portcheck.KeyVariable), ports, os.Stdout); err != nil {
				fmt.Println(err)
				os.Exit(1)
			}
		},
	}
	command.Flags().DurationVar(&duration, "duration", 30*time.Second, "how long to answer")

	return command
}
