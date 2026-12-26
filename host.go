package main

import (
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// hostDoer sends one host callback and decodes its result into out.
// Implementations exist for the ABI v1 C callback and the ABI v2 wire client.
type hostDoer interface {
	Do(method string, in, out any) error
}

// hostTransport is the small host surface the warmup scheduler uses.
type hostTransport interface {
	AuthList() ([]pluginapi.HostAuthFileEntry, error)
	ExecuteModel(pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error)
}

type doerHost struct {
	doer hostDoer
}

type hostAuthListResponse struct {
	Files []pluginapi.HostAuthFileEntry `json:"files"`
}

func (h doerHost) AuthList() ([]pluginapi.HostAuthFileEntry, error) {
	if h.doer == nil {
		return nil, fmt.Errorf("host callback transport is unavailable")
	}
	var out hostAuthListResponse
	if err := h.doer.Do(pluginabi.MethodHostAuthList, struct{}{}, &out); err != nil {
		return nil, err
	}
	return out.Files, nil
}

func (h doerHost) ExecuteModel(req pluginapi.HostModelExecutionRequest) (pluginapi.HostModelExecutionResponse, error) {
	if h.doer == nil {
		return pluginapi.HostModelExecutionResponse{}, fmt.Errorf("host callback transport is unavailable")
	}
	var out pluginapi.HostModelExecutionResponse
	if err := h.doer.Do(pluginabi.MethodHostModelExecute, req, &out); err != nil {
		return out, err
	}
	return out, nil
}
