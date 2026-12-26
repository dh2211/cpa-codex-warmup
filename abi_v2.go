package main

/*
#include <stdint.h>
*/
import "C"

import (
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/native"
)

type wireHostDoer struct {
	client wire.HostClient
}

func (d wireHostDoer) Do(method string, in, out any) error {
	return d.client.Do(method, in, out, false)
}

func handleV2Frame(call *wire.Call) (*wire.Result, error) {
	if call == nil {
		return nil, pluginabi.NewError("invalid_call", "nil plugin call")
	}
	method := call.Method()
	var doer hostDoer
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		doer = wireHostDoer{client: call.HostClient()}
	}
	out, err := dispatchRPC(method, rpcRequest{call: call}, doer)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = struct{}{}
	}
	return &wire.Result{Data: out}, nil
}

//export cliproxy_plugin_init_v2
func cliproxy_plugin_init_v2(host, plugin unsafe.Pointer) C.int {
	return C.int(native.Init(host, plugin, handleV2Frame, runtimeSingleton.shutdown))
}
