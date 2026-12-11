package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/coder/websocket"
	gql "github.com/graphql-go/graphql"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
	relayws "github.com/frinknet/caddy-relay/pkg/ws"
)

// wsSubprotocols lists the subprotocols we speak. graphql-transport-ws is the
// modern graphql-ws; the others are the legacy subscriptions protocol and its
// alias, which older Hasura/Apollo clients still request.
var wsSubprotocols = []string{"graphql-transport-ws", "graphql-ws", "subscriptions-transport-ws"}

// isWebSocketUpgrade reports whether the request is a WebSocket handshake.
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// serveWS runs subscriptions (and queries) over a WebSocket, speaking the
// graphql-ws subprotocol the standard clients use. SSE stays available for
// clients that prefer it; this is the standards-compatible path. The Caddy
// hijack unwrap is reused from caddy-relay rather than duplicated.
func (m *GraphQL) serveWS(w http.ResponseWriter, r *http.Request, schema gql.Schema, role string, claims map[string]any) error {
	c, err := websocket.Accept(relayws.UpgradeWriter(w), r, &websocket.AcceptOptions{Subprotocols: wsSubprotocols})
	if err != nil {
		return err
	}
	defer c.Close(websocket.StatusNormalClosure, "")

	base := r.Context()
	var writeMu sync.Mutex
	var mu sync.Mutex
	cancels := map[string]context.CancelFunc{}

	write := func(v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		return c.Write(base, websocket.MessageText, data)
	}

	for {
		_, data, err := c.Read(base)
		if err != nil {
			break
		}
		var msg struct {
			Type    string          `json:"type"`
			ID      string          `json:"id"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "connection_init":
			_ = write(map[string]any{"type": "connection_ack"})
		case "ping":
			_ = write(map[string]any{"type": "pong"})
		case "subscribe", "start":
			var p graphQLRequest
			_ = json.Unmarshal(msg.Payload, &p)
			sctx, cancel := context.WithCancel(graphql.WithClaims(base, claims))
			mu.Lock()
			cancels[msg.ID] = cancel
			mu.Unlock()
			go m.runWSOp(schema, sctx, cancel, msg.ID, p, role, write, &mu, cancels)
		case "stop", "complete":
			mu.Lock()
			if cancel, ok := cancels[msg.ID]; ok {
				cancel()
			}
			mu.Unlock()
		case "connection_terminate":
			return nil
		}
	}
	return nil
}

func (m *GraphQL) runWSOp(schema gql.Schema, ctx context.Context, cancel context.CancelFunc, id string, p graphQLRequest, role string, write func(any) error, mu *sync.Mutex, cancels map[string]context.CancelFunc) {
	defer func() {
		mu.Lock()
		delete(cancels, id)
		mu.Unlock()
		cancel()
	}()
	doc, err := m.parseAndValidate(p.Query, role, &schema)
	if err != nil {
		_ = write(map[string]any{"type": "next", "id": id, "payload": map[string]any{"errors": []string{err.Error()}}})
		_ = write(map[string]any{"type": "complete", "id": id})
		return
	}
	if isSubscriptionQuery(p.Query) {
		// Subscribe has no AST field; it re-parses per stream start (acceptable
		// since a subscription is a long-lived stream, not a per-message cost).
		for res := range gql.Subscribe(gql.Params{
			Schema:         schema,
			RequestString:  p.Query,
			VariableValues: p.Variables,
			OperationName:  p.OperationName,
			Context:        ctx,
		}) {
			if err := write(map[string]any{"type": "next", "id": id, "payload": res}); err != nil {
				return
			}
		}
	} else {
		res := gql.Execute(gql.ExecuteParams{
			Schema:        schema,
			AST:           doc,
			OperationName: p.OperationName,
			Args:          p.Variables,
			Context:       ctx,
		})
		_ = write(map[string]any{"type": "next", "id": id, "payload": res})
	}
	_ = write(map[string]any{"type": "complete", "id": id})
}

func isSubscriptionQuery(q string) bool {
	return strings.HasPrefix(strings.TrimSpace(q), "subscription")
}
