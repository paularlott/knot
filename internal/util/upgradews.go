package util

import (
	"net/http"
	"time"

	"github.com/gorilla/websocket"
	"github.com/paularlott/knot/internal/log"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:    32768,
	WriteBufferSize:   32768,
	HandshakeTimeout:  10 * time.Second,
	EnableCompression: true,
	CheckOrigin:       CheckWSOrigin,
}

// Upgrade the connection to a websocket connection
func UpgradeToWS(w http.ResponseWriter, r *http.Request) *websocket.Conn {
	// Upgrade the connection to a websocket
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		log.WithError(err).Error("ws: error while upgrading:")
		return nil
	}

	return ws
}
