package panel

import (
	"context"
	"encoding/json"
	"fmt"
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
		return nil, fmt.Errorf("解码节点更新命令失败: %w", err)
	}
	if err := checkPanelEnvelope(envelope.Code, "", nodeUpdateCommandPath); err != nil {
		return nil, err
	}
	return envelope.Data, nil
}
