package command_spaces

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/gorilla/websocket"
	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/command/cmdutil"
)

var LogsCmd = &cli.Command{
	Name:        "logs",
	Usage:       "Show the logs from a space",
	Description: "Display the logs for a space.",
	Arguments: []cli.Argument{
		&cli.StringArg{
			Name:     "space",
			Usage:    "The name of the space to show logs for",
			Required: true,
		},
	},
	MaxArgs: cli.NoArgs,
	Flags: []cli.Flag{
		&cli.BoolFlag{
			Name:         "follow",
			Aliases:      []string{"f"},
			Usage:        "Follow the logs.",
			DefaultValue: false,
		},
	},
	Run: func(ctx context.Context, cmd *cli.Command) error {
		spaceName := cmd.GetStringArg("space")
		follow := cmd.GetBool("follow")
		client, err := cmdutil.GetClient(cmd)
		if err != nil {
			return err
		}

		// The logs stream takes the space's ID, so resolve a name to it
		spaceId, err := resolveSpaceId(ctx, client, spaceName)
		if err != nil {
			return err
		}

		// Get server info from client
		baseURL := client.GetBaseURL()
		token := client.GetAuthToken()
		wsURL := "ws" + baseURL[4:] + fmt.Sprintf("/logs/%s/stream", spaceId)
		header := http.Header{"Authorization": []string{fmt.Sprintf("Bearer %s", token)}}

		// Connect to the websocket at /logs/<spaceId>/stream and print the logs
		dialer := websocket.DefaultDialer
		dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: cmd.GetBool("tls-skip-verify")}
		dialer.HandshakeTimeout = 5 * time.Second
		ws, response, err := dialer.Dial(wsURL, header)
		if err != nil {
			return cmdutil.WebSocketError(fmt.Sprintf("couldn't open the logs of space %q", spaceName), response, err)
		}
		defer ws.Close()

		empty := true
		for {
			_, message, err := ws.ReadMessage()
			if err != nil {
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					fmt.Fprintln(os.Stderr, cmdutil.FormatError(fmt.Errorf("lost the log stream of space %q: %w", spaceName, err)))
				}
				break
			}

			// if message is just a byte of 0 then end of history
			if len(message) == 1 && message[0] == 0 && !follow {
				if empty {
					if space, _, err := client.GetSpace(ctx, spaceId); err == nil {
						fmt.Fprintln(os.Stderr, noLog(space))
					}
				}
				break
			}

			empty = false
			fmt.Print(string(message))
		}
		return nil
	},
}

// noLog says why there is nothing to show for a space.
func noLog(space *apiclient.SpaceDefinition) string {
	switch {
	case space.IsDeployed:
		return space.Name + " has no log yet."
	case space.IsPending:
		return space.Name + " is starting and has no log yet."
	case space.StartFailed:
		return space.Name + " failed to start, but the log of that start is no longer available. Start it again to see why."
	default:
		return space.Name + " isn't running and has no log."
	}
}
