package panel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	nodeUpdateCommandPath = "/v1/server/update/command"
	nodeUpdateEventsPath  = "/v1/server/update/events"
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

func (c *ServerClient) StreamNodeUpdateCommands(ctx context.Context, receive func(NodeUpdateCommand) error) error {
	body, err := c.openDownlink(ctx, nodeUpdateEventsPath, true)
	if err != nil {
		return err
	}
	defer body.Close()
	return readNodeUpdateCommands(body, receive)
}

func readNodeUpdateCommands(source io.Reader, receive func(NodeUpdateCommand) error) error {
	scanner := bufio.NewScanner(source)
	scanner.Buffer(make([]byte, 1024), 64*1024)
	var data strings.Builder
	dispatch := func() error {
		if data.Len() == 0 {
			return nil
		}
		var command NodeUpdateCommand
		if err := json.Unmarshal([]byte(strings.TrimSuffix(data.String(), "\n")), &command); err != nil {
			return fmt.Errorf("解码 SSE 更新 JSON 失败: %w", err)
		}
		data.Reset()
		if command.Nonce == "" || command.Version == "" {
			return fmt.Errorf("节点更新命令缺少 nonce 或版本")
		}
		return receive(command)
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data.WriteString(strings.TrimPrefix(line, "data:"))
			data.WriteByte('\n')
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("读取节点更新 SSE 失败: %w", err)
	}
	return io.EOF
}

func (c *ServerClient) ReportNodeUpdate(ctx context.Context, report NodeUpdateReport) error {
	response, err := c.Client.R().
		SetContext(ctx).
		SetHeader("Accept", "application/json").
		SetBody(report).
		ForceContentType("application/json").
		Post(nodeUpdateReportPath)
	if err != nil {
		return fmt.Errorf("访问 %s 失败: %w", nodeUpdateReportPath, requestError(err))
	}
	if response.StatusCode() == http.StatusConflict {
		return ErrNodeUpdateCommandChanged
	}
	if response.StatusCode() != http.StatusOK {
		return fmt.Errorf("上报更新结果失败: HTTP %d", response.StatusCode())
	}
	var envelope responseEnvelope
	if err := json.Unmarshal(response.Body(), &envelope); err != nil {
		return fmt.Errorf("解码更新结果失败: %w", err)
	}
	if envelope.Code == http.StatusConflict || envelope.Msg == "UPDATE_COMMAND_CHANGED" {
		return ErrNodeUpdateCommandChanged
	}
	return checkPanelEnvelope(envelope.Code, "", nodeUpdateReportPath)
}
