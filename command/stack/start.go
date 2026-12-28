package command_stack

import (
	"context"
	"fmt"
	"strings"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/command/cmdutil"
)

var StartCmd = &cli.Command{
	Name:        "start",
	Usage:       "Start a stack",
	Description: "Start all spaces in the named stack.",
	Arguments: []cli.Argument{
		&cli.StringArg{
			Name:     "stack",
			Usage:    "The name of the stack to start",
			Required: true,
		},
	},
	MaxArgs: cli.NoArgs,
	Run: func(ctx context.Context, cmd *cli.Command) error {
		stackName := cmd.GetStringArg("stack")
		fmt.Println("Starting stack: ", stackName)

		client, err := cmdutil.GetClient(cmd)
		if err != nil {
			return err
		}

		_, err = client.StartStack(context.Background(), stackName)
		if err != nil {
			return startError("start", stackName, err)
		}

		fmt.Println("Stack started: ", stackName)
		return nil
	},
}

// startError words why a stack was not started or restarted. The quota and the
// schedule are nothing to look into the server logs for, as for other errors of 500 up.
func startError(action, stackName string, err error) error {
	if he := apiclient.AsHTTPError(err); he != nil {
		if he.StatusCode == 507 {
			return fmt.Errorf("couldn't %s stack %q: it would exceed your resource quota; stop another space first", action, stackName)
		}
		if he.StatusCode == 503 && strings.HasSuffix(he.ServerMessage, "outside of schedule") {
			return fmt.Errorf("couldn't %s stack %q: %s", action, stackName, he.ServerMessage)
		}
	}
	return fmt.Errorf("couldn't %s stack %q: %w", action, stackName, err)
}
