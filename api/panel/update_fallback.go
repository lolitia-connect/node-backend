package panel

import (
	"context"
	"encoding/json"

	"github.com/perfect-panel/ppanel-node/common/logx"
)

func (c *ServerClient) GetNodeUpdateCommand(ctx context.Context) (*NodeUpdateCommand, error) {
	body, err := c.openDownlink(ctx, nodeUpdateCommandPath, false)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var envelope struct {
		Code int                `json:"code"`
		Data *NodeUpdateCommand `json:"data"`
	}
	if err := json.NewDecoder(body).Decode(&envelope); err != nil {
		return nil, logx.RedactError("decode node update command", err)
	}
	if err := checkPanelEnvelope(envelope.Code, nodeUpdateCommandPath); err != nil {
		return nil, err
	}
	return envelope.Data, nil
}
