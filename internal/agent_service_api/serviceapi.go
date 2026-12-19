package agent_service_api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/paularlott/knot/internal/agentapi/agent_client"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"

	"github.com/paularlott/knot/internal/log"
)

var agentClient *agent_client.AgentClient

// sendLogMessage is indirected through a var so tests can capture messages
// without a live agent client.
var sendLogMessage = func(service string, level msg.LogLevel, message string, fields map[string]string) {
	agentClient.SendStructuredLogMessage(service, level, message, fields)
}

func ListenAndServe(agent *agent_client.AgentClient) {
	cfg := config.GetAgentConfig()
	agentClient = agent

	log.Debug("starting agent service api", "port", cfg.APIPort)

	go func() {

		router := http.NewServeMux()
		router.HandleFunc("POST /logs", limitBody(handleLogMessage))
		router.HandleFunc("POST /gelf", limitBody(handleGelf))
		router.HandleFunc("POST /loki/api/v1/push", limitBody(handleLoki))
		router.HandleFunc("POST /insert/jsonline", limitBody(handleVictoriaLogs))
		router.HandleFunc("POST /event", unlessLocked(limitBody(handleEvent)))
		router.HandleFunc("GET /packages/knot.zip", handlePackageKnotZip)
		router.HandleFunc("GET /packages/libs.zip", unlessLocked(handlePackageLibsZip))
		router.HandleFunc("GET /connect", handleConnect)

		// Run the http server
		server := &http.Server{
			Addr:         fmt.Sprintf(":%d", cfg.APIPort),
			Handler:      router,
			ReadTimeout:  10 * time.Second,
			WriteTimeout: 10 * time.Second,
		}

		if err := server.ListenAndServe(); err != http.ErrServerClosed {
			log.WithError(err).Fatal("log sink")
		}
	}()
}

// maxRequestBody caps the body of a request to the agent's local log and
// event endpoints. Any process in the space can post to them; a log batch
// is rarely more than a few hundred kilobytes, and each record is trimmed
// to well under the server's limit before it is sent (see
// msg.TrimLogMessage).
const maxRequestBody = 8 << 20 // 8 MiB

// limitBody reads the request body, up to maxRequestBody, before the
// handler runs, and answers 413 for a larger one.
func limitBody(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxRequestBody {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
		r.Body.Close()
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next(w, r)
	}
}
