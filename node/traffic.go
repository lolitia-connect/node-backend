package node

import (
	"context"
	"errors"
	"sync"

	"github.com/perfect-panel/ppanel-node/api/panel"
)

type trafficDestination struct {
	host, secret, protocol string
	protocolID             string
	id                     int
}

type trafficBatch struct {
	client *panel.NodeClient
	users  map[int]panel.UserTraffic
}

func (b *trafficBatch) add(delta panel.UserTraffic) {
	value := b.users[delta.UID]
	value.UID = delta.UID
	value.Upload += delta.Upload
	value.Download += delta.Download
	b.users[delta.UID] = value
}

// trafficQueue survives core replacement, including reports for removed nodes.
// The panel has no idempotency key, so failed/ambiguous requests are retried with
// at-least-once delivery; successful batches are removed only after an ACK.
type trafficQueue struct {
	reportMu sync.Mutex // Serializes reports without blocking producers on panel I/O.
	mu       sync.Mutex
	pending  map[trafficDestination]*trafficBatch
}

func newTrafficQueue() *trafficQueue {
	return &trafficQueue{pending: make(map[trafficDestination]*trafficBatch)}
}

func (q *trafficQueue) add(client *panel.NodeClient, traffic []panel.UserTraffic) {
	if len(traffic) == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	key := trafficDestination{client.APIHost, client.SecretKey, client.NodeType, client.ProtocolID, client.NodeId}
	batch := q.pending[key]
	if batch == nil {
		batch = &trafficBatch{users: make(map[int]panel.UserTraffic)}
		q.pending[key] = batch
	}
	batch.client = client
	for _, delta := range traffic {
		batch.add(delta)
	}
}

func (q *trafficQueue) report(ctx context.Context) error {
	q.reportMu.Lock()
	defer q.reportMu.Unlock()

	q.mu.Lock()
	batches := q.pending
	if len(batches) == 0 {
		q.mu.Unlock()
		return nil
	}
	q.pending = make(map[trafficDestination]*trafficBatch)
	q.mu.Unlock()
	defer q.restore(batches)

	var result error
	for key, batch := range batches {
		if err := ctx.Err(); err != nil {
			return errors.Join(result, err)
		}
		traffic := make([]panel.UserTraffic, 0, len(batch.users))
		for _, value := range batch.users {
			traffic = append(traffic, value)
		}
		if err := batch.client.ReportUserTraffic(ctx, &traffic); err != nil {
			result = errors.Join(result, err)
			continue
		}
		delete(batches, key)
	}
	return result
}

func (q *trafficQueue) restore(unacked map[trafficDestination]*trafficBatch) {
	if len(unacked) == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for key, batch := range unacked {
		if current := q.pending[key]; current != nil {
			for _, delta := range batch.users {
				current.add(delta)
			}
		} else {
			q.pending[key] = batch
		}
	}
}

func (c *Controller) collectTraffic(threshold int) []panel.UserTraffic {
	if c.ingress != nil {
		c.ingress.mu.Lock()
		defer c.ingress.mu.Unlock()
		var traffic []panel.UserTraffic
		for _, route := range c.ingress.routes {
			traffic = append(traffic, c.collectRouteTraffic(route.tag, threshold)...)
		}
		return traffic
	}
	return c.collectRouteTraffic(c.tag, threshold)
}

func (c *Controller) collectRouteTraffic(tag string, threshold int) []panel.UserTraffic {
	traffic, _ := c.server.GetUserTrafficSlice(tag, threshold)
	c.traffic.add(c.apiClient, traffic)
	return traffic
}
