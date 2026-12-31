package panel

import (
	"context"
	"strconv"
	"time"

	serverv1 "github.com/perfect-panel/ppanel-node/api/server/v1"
)

type NodeInfo struct {
	Id                     int
	Type                   string
	PushInterval           int
	PullInterval           int
	TrafficReportThreshold int
	ACMEEmail              string
	ACMECADirURL           string
	Protocol               *Protocol
}

type ServerPushStatusRequest struct {
	AlyraServices map[string]string `json:"alyra_services,omitempty"`
	AlyraRevision string            `json:"alyra_revision,omitempty"`
	Cpu           float64           `json:"cpu"`
	Mem           float64           `json:"mem"`
	Disk          float64           `json:"disk"`
	UpdatedAt     int64             `json:"updated_at"`
}

type NodeStatus struct {
	CPU    float64
	Mem    float64
	Disk   float64
	Uptime uint64
}

func (c *NodeClient) ReportNodeStatus(nodeStatus *NodeStatus) (err error) {
	return c.ReportNodeStatusContext(context.Background(), nodeStatus)
}

func (c *NodeClient) ReportNodeStatusContext(ctx context.Context, nodeStatus *NodeStatus) error {
	const p = "/v1/server/status"
	request := c.Client.R().SetContext(ctx).
		SetHeader("X-Node-Alyra-Ingress", "1").
		SetHeader("X-Node-Uptime", strconv.FormatUint(nodeStatus.Uptime, 10))
	if c.Version != "" {
		request.SetHeader("X-Node-Version", c.Version)
	}
	sampledAt := time.Now().UnixMilli()
	applied := c.appliedIngress.Load()
	if c.UseProtobuf && applied == nil {
		if err := setProtobufRequestBody(request, &serverv1.PushServerStatusRequest{
			Cpu: nodeStatus.CPU, Mem: nodeStatus.Mem, Disk: nodeStatus.Disk, UpdatedAt: sampledAt,
		}); err != nil {
			return err
		}
	} else {
		var services map[string]string
		var revision string
		if applied != nil {
			services, revision = applied.Services, applied.Revision
		}
		request.SetBody(ServerPushStatusRequest{
			AlyraServices: services, AlyraRevision: revision,
			Cpu: nodeStatus.CPU, Mem: nodeStatus.Mem, Disk: nodeStatus.Disk, UpdatedAt: sampledAt,
		}).ForceContentType("application/json")
	}
	r, err := request.Post(p)
	if err != nil {
		return requestError(p, err)
	}
	return checkPanelResponse(r, p)
}
