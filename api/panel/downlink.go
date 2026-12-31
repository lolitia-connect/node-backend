package panel

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/perfect-panel/ppanel-node/common/logx"
)

const nodeDownlinkEventsPath = "/v1/server/downlink/events"

func ProtocolSelector(protocolType, protocolID string) string {
	return protocolType + ":" + protocolID
}

type ServerDownlinkSnapshot struct {
	Config *Data                  `json:"config"`
	Users  map[string][]UserInfo  `json:"users"`
	Alive  map[string]map[int]int `json:"alive"`
}

type NodeDownlinkEvent struct {
	Type       string                  `json:"type"`
	Snapshot   *ServerDownlinkSnapshot `json:"snapshot,omitempty"`
	Protocol   string                  `json:"protocol,omitempty"`
	ProtocolID string                  `json:"protocol_id,omitempty"`
	Alive      map[int]int             `json:"alive,omitempty"`
	Nonce      string                  `json:"nonce,omitempty"`
	Version    string                  `json:"version,omitempty"`
}

func (c *ServerClient) StreamNodeDownlinkEvents(ctx context.Context, receive func(NodeDownlinkEvent) error) error {
	return c.streamDownlink(ctx, c.Client.GetClient().Timeout, time.Minute, receive)
}

func (c *ServerClient) streamDownlink(ctx context.Context, initial, idle time.Duration, receive func(NodeDownlinkEvent) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// Neither HTTP headers nor a ready event prove that a proxy flushes snapshots.
	watchdog := time.AfterFunc(initial, func() { cancel(context.DeadlineExceeded) })
	defer watchdog.Stop()
	body, err := c.openDownlink(ctx, nodeDownlinkEventsPath, true)
	if err == nil {
		defer body.Close()
		started := false
		activity := func() {
			if started {
				watchdog.Reset(idle)
			}
		}
		err = readNodeDownlinkEvents(body, activity, func(event NodeDownlinkEvent) error {
			if event.Type == "server.snapshot" {
				if err := event.Snapshot.validate(); err != nil {
					return err
				}
				started = true
			}
			activity()
			return receive(event)
		})
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

func (s *ServerDownlinkSnapshot) validate() error {
	if s == nil || s.Config == nil || s.Config.Protocols == nil {
		return fmt.Errorf("missing downlink configuration")
	}
	for _, p := range *s.Config.Protocols {
		key := ProtocolSelector(p.Type, p.ID)
		_, hasAlive := s.Alive[key]
		if s.Users[key] == nil || !hasAlive {
			return fmt.Errorf("incomplete protocol downlink snapshot")
		}
		if err := p.AlyraIngress.ValidateUsers(s.Users[key]); err != nil {
			return err
		}
	}
	return nil
}

func readNodeDownlinkEvents(source io.Reader, heartbeat func(), receive func(NodeDownlinkEvent) error) error {
	scanner := bufio.NewScanner(source)
	scanner.Buffer(make([]byte, 1024), 64<<20)
	var data []byte
	dispatch := func() error {
		if len(data) == 0 {
			return nil
		}
		var event NodeDownlinkEvent
		if err := json.Unmarshal(data, &event); err != nil {
			return logx.RedactError("decode node downlink event", err)
		}
		data = data[:0]
		if event.Type == "" {
			return fmt.Errorf("node downlink event type is missing")
		}
		return receive(event)
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			heartbeat()
			continue
		}
		payload, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		if len(data)+len(payload) > 64<<20 {
			return fmt.Errorf("downlink event too large")
		}
		if len(payload) > 0 && payload[0] == ' ' {
			payload = payload[1:]
		}
		data = append(data, payload...)
		data = append(data, '\n')
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read node downlink sse: %w", err)
	}
	return io.EOF
}
