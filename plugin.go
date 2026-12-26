package main

import (
	"encoding/json"
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var runtimeSingleton = newPluginRuntime()

type lifecycleRequest struct {
	ConfigYAML         []byte `json:"config_yaml"`
	SchemaVersion      uint32 `json:"schema_version"`
	MultiAuthProviders bool   `json:"multi_auth_providers,omitempty"`
}

type registrationCapabilities struct {
	ManagementAPI bool `json:"management_api"`
}

type registration struct {
	SchemaVersion uint32                   `json:"schema_version"`
	Metadata      pluginapi.Metadata       `json:"metadata"`
	Capabilities  registrationCapabilities `json:"capabilities"`
}

func negotiatedSchemaVersion(hostSchemaVersion uint32) uint32 {
	if hostSchemaVersion == 0 || hostSchemaVersion > pluginabi.SchemaVersion {
		return pluginabi.SchemaVersion
	}
	return hostSchemaVersion
}

func pluginRegistration(hostSchemaVersion uint32) registration {
	return registration{
		SchemaVersion: negotiatedSchemaVersion(hostSchemaVersion),
		Metadata: pluginapi.Metadata{
			Name:             pluginID,
			Version:          pluginVersion,
			Author:           "dh",
			GitHubRepository: "https://github.com/dh2211/cpa-codex-warmup",
			ConfigFields:     configFields(),
		},
		Capabilities: registrationCapabilities{ManagementAPI: true},
	}
}

type wireDecodeCall interface {
	Decode(any) error
}

type rpcRequest struct {
	raw  []byte
	call wireDecodeCall
}

func (r rpcRequest) present() bool {
	return r.call != nil || len(r.raw) > 0
}

func (r rpcRequest) decode(dst any) error {
	if r.call != nil {
		return r.call.Decode(dst)
	}
	if len(r.raw) == 0 {
		return nil
	}
	return json.Unmarshal(r.raw, dst)
}

func dispatchRPC(method string, req rpcRequest, doer hostDoer) (any, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		var lifecycle lifecycleRequest
		if req.present() {
			if err := req.decode(&lifecycle); err != nil {
				return nil, pluginabi.NewError("invalid_request", fmt.Sprintf("decode lifecycle request: %v", err))
			}
		}
		cfg, err := parseConfig(lifecycle.ConfigYAML)
		if err != nil {
			return nil, pluginabi.NewError("invalid_config", err.Error(), 400)
		}
		if doer == nil {
			return nil, pluginabi.NewError("host_unavailable", "host callback transport is unavailable")
		}
		transport := doerHost{doer: doer}
		if method == pluginabi.MethodPluginRegister {
			err = runtimeSingleton.register(transport, cfg)
		} else {
			err = runtimeSingleton.reconfigure(transport, cfg)
		}
		if err != nil {
			code := "plugin_register_failed"
			if method == pluginabi.MethodPluginReconfigure {
				code = "plugin_reconfigure_failed"
			}
			return nil, pluginabi.NewError(code, err.Error())
		}
		return pluginRegistration(lifecycle.SchemaVersion), nil
	case pluginabi.MethodPluginQuiesce:
		runtimeSingleton.quiesce()
		return struct{}{}, nil
	case pluginabi.MethodPluginShutdown:
		runtimeSingleton.shutdown()
		return struct{}{}, nil
	case pluginabi.MethodManagementRegister:
		return managementRegistrationResponse(), nil
	case pluginabi.MethodManagementHandle:
		var mreq managementRequest
		if req.present() {
			if err := req.decode(&mreq); err != nil {
				return nil, pluginabi.NewError("invalid_request", fmt.Sprintf("decode management request: %v", err))
			}
		}
		return runtimeSingleton.handleManagement(mreq), nil
	default:
		return nil, pluginabi.NewError("unknown_method", "unknown method: "+method)
	}
}

func main() {}
