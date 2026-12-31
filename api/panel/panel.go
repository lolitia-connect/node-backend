package panel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/perfect-panel/ppanel-node/common/logx"
	"github.com/perfect-panel/ppanel-node/conf"
)

const CertificateSHA256Header = "X-Node-Certificate-SHA256"

type NodeClient struct {
	Client      *resty.Client
	APIHost     string
	SecretKey   string
	NodeType    string
	ProtocolID  string
	NodeId      int
	Version     string
	UseProtobuf bool
	userEtag    string
	UserList    *UserListBody

	InitialAlyraRevision string
	appliedIngress       atomic.Pointer[AlyraIngress]
}

type ServerClient struct {
	Client           *resty.Client
	APIHost          string
	SecretKey        string
	ServerId         int
	ServerConfigEtag string
	responseBodyHash string
	UseProtobuf      bool
	useJSONConfig    bool
}

// Transport errors can contain the full request URL or a redirect URL.
func requestError(path string, err error) error {
	detail := "http request failed"
	if errors.Is(err, context.Canceled) {
		detail = "request canceled"
	} else if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		detail = "request timed out"
	} else if _, ok := errors.AsType[*net.DNSError](err); ok {
		detail = "dns lookup failed"
	} else if errno, ok := errors.AsType[syscall.Errno](err); ok {
		detail = errno.Error()
	}
	return fmt.Errorf("%s: %w", path, logx.RedactError(detail, err))
}

func redactRequestURL(_ *resty.Request, err error) {
	if e, ok := errors.AsType[*url.Error](err); ok {
		e.URL, _, _ = strings.Cut(e.URL, "?")
	}
}

func (c *ServerClient) ResetConfigCache() {
	c.ServerConfigEtag = ""
	c.responseBodyHash = ""
}

func NewNodeClient(c *conf.NodeApiConfig) (*NodeClient, error) {
	client := resty.New()
	client.SetRetryCount(0)
	if c.Timeout > 0 {
		client.SetTimeout(time.Duration(c.Timeout) * time.Second)
	} else {
		client.SetTimeout(30 * time.Second)
	}
	client.OnError(redactRequestURL)
	client.SetBaseURL(c.APIHost)
	// Check node type
	c.NodeType = strings.ToLower(c.NodeType)
	if !IsSupportedProtocol(c.NodeType) {
		return nil, fmt.Errorf("unsupported node type: %s", c.NodeType)
	}
	// set params
	client.SetQueryParams(map[string]string{
		"protocol":    c.NodeType,
		"protocol_id": c.ProtocolID,
		"server_id":   strconv.Itoa(c.NodeID),
		"secret_key":  c.SecretKey,
	})
	return &NodeClient{
		Client:      client,
		SecretKey:   c.SecretKey,
		APIHost:     c.APIHost,
		NodeType:    c.NodeType,
		ProtocolID:  c.ProtocolID,
		NodeId:      c.NodeID,
		UseProtobuf: c.UseProtobuf,
		UserList:    &UserListBody{},
	}, nil
}

// SetCertificateSHA256 attaches the normalized certificate fingerprint to all
// subsequent requests made by this node client. The fingerprint is set only
// for self-signed nodes by the node controller.
func (c *NodeClient) SetCertificateSHA256(fingerprint string) {
	if c == nil || c.Client == nil {
		return
	}
	fingerprint = strings.ToLower(strings.TrimSpace(fingerprint))
	if fingerprint == "" {
		c.Client.Header.Del(CertificateSHA256Header)
		return
	}
	c.Client.SetHeader(CertificateSHA256Header, fingerprint)
}

func NewServerClient(c *conf.ServerApiConfig) *ServerClient {
	client := resty.New()
	client.SetRetryCount(0)
	if c.Timeout > 0 {
		client.SetTimeout(time.Duration(c.Timeout) * time.Second)
	} else {
		client.SetTimeout(30 * time.Second)
	}
	client.OnError(redactRequestURL)
	client.SetBaseURL(c.ApiHost)
	client.SetQueryParams(map[string]string{
		"secret_key": c.SecretKey,
		"server_id":  strconv.Itoa(c.ServerId),
	})
	return &ServerClient{
		Client:    client,
		APIHost:   c.ApiHost,
		SecretKey: c.SecretKey,
		ServerId:  c.ServerId,
	}
}

// IsSupportedProtocol reports whether this node binary can consume and run a
// server protocol. PPanel may return more protocol types than a node release
// supports; callers use this to leave unsupported configurations untouched.
func IsSupportedProtocol(protocol string) bool {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "vmess", "trojan", "shadowsocks", "tuic", "hysteria", "hysteria2", "anytls", "vless", "nowhere", "mieru":
		return true
	default:
		return false
	}
}
