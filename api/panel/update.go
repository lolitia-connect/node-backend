package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

const (
	nodeUpdateCommandPath = "/v1/server/update/command"
	nodeUpdateReportPath  = "/v1/server/update/report"
)

var ErrNodeUpdateCommandChanged = errors.New("node update command changed")

type NodeUpdateCommand struct {
	Nonce   string `json:"nonce"`
	Version string `json:"version"`
}

type NodeUpdateReport struct {
	Nonce   string `json:"nonce"`
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (c *ServerClient) GetNodeUpdateCommand(ctx context.Context) (*NodeUpdateCommand, error) {
	url := c.APIHost + nodeUpdateCommandPath
	response, err := c.Client.R().
		SetContext(ctx).
		SetHeader("Accept", "application/json").
		Get(nodeUpdateCommandPath)
	if err != nil {
		return nil, fmt.Errorf("访问 %s 失败: %w", url, err)
	}
	if err := checkHTTPResponse(response, url); err != nil {
		return nil, err
	}
	var envelope struct {
		Code int                `json:"code"`
		Msg  string             `json:"msg"`
		Data *NodeUpdateCommand `json:"data"`
	}
	if err := json.Unmarshal(response.Body(), &envelope); err != nil {
		return nil, fmt.Errorf("解码更新指令失败: %w", err)
	}
	if err := checkPanelEnvelope(envelope.Code, envelope.Msg, url); err != nil {
		return nil, err
	}
	return envelope.Data, nil
}

func (c *ServerClient) ReportNodeUpdate(ctx context.Context, report NodeUpdateReport) error {
	url := c.APIHost + nodeUpdateReportPath
	response, err := c.Client.R().
		SetContext(ctx).
		SetHeader("Accept", "application/json").
		SetBody(report).
		ForceContentType("application/json").
		Post(nodeUpdateReportPath)
	if err != nil {
		return fmt.Errorf("访问 %s 失败: %w", url, err)
	}
	if response.StatusCode() == http.StatusConflict {
		return ErrNodeUpdateCommandChanged
	}
	if err := checkHTTPResponse(response, url); err != nil {
		return err
	}
	var envelope responseEnvelope
	if err := json.Unmarshal(response.Body(), &envelope); err != nil {
		return fmt.Errorf("解码更新结果失败: %w", err)
	}
	if envelope.Code == http.StatusConflict || envelope.Msg == "UPDATE_COMMAND_CHANGED" {
		return ErrNodeUpdateCommandChanged
	}
	return checkPanelEnvelope(envelope.Code, envelope.Msg, url)
}
