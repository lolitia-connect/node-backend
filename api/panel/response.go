package panel

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/go-resty/resty/v2"
	"github.com/perfect-panel/ppanel-node/common/logx"
)

type responseEnvelope struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

// Panel responses can echo request parameters and configuration. Return only status or envelope codes.
func checkHTTPResponse(r *resty.Response, path string) error {
	if r == nil {
		return fmt.Errorf("%s: empty panel response", path)
	}
	if r.StatusCode() >= http.StatusBadRequest {
		return fmt.Errorf("%s: http status %d", path, r.StatusCode())
	}
	return nil
}

func checkPanelEnvelope(code int, path string) error {
	if code == 0 || code == http.StatusOK {
		return nil
	}
	return fmt.Errorf("%s: panel error code %d", path, code)
}

func checkPanelResponse(r *resty.Response, path string) error {
	if isProtobufResponse(r) {
		result, err := unmarshalProtobufResult(r.Body())
		if err != nil {
			return err
		}
		if err := checkHTTPResponse(r, path); err != nil {
			return err
		}
		return checkPanelEnvelope(int(result.Code), path)
	}
	if err := checkHTTPResponse(r, path); err != nil {
		return err
	}
	body := r.Body()
	if len(body) == 0 {
		return nil
	}
	var resp responseEnvelope
	if err := json.Unmarshal(body, &resp); err != nil {
		return logx.RedactError("decode panel response", err)
	}
	return checkPanelEnvelope(resp.Code, path)
}
