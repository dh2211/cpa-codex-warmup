//go:build !cpa_v2_only

package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static int call_host_api_with(const cliproxy_host_api* host, const char* method, const uint8_t* request, size_t request_len, cliproxy_buffer* response) {
	if (host == NULL || host->call == NULL) {
		return 1;
	}
	return host->call(host->host_ctx, method, request, request_len, response);
}

static void free_host_buffer_with(const cliproxy_host_api* host, void* ptr, size_t len) {
	if (host != NULL && host->free_buffer != NULL && ptr != NULL) {
		host->free_buffer(ptr, len);
	}
}
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"sync"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

type legacyEnvelope struct {
	OK     bool             `json:"ok"`
	Result json.RawMessage  `json:"result,omitempty"`
	Error  *pluginabi.Error `json:"error,omitempty"`
}

var (
	legacyHostMu  sync.RWMutex
	legacyHostPtr unsafe.Pointer
)

type legacyHostDoer struct{}

func (legacyHostDoer) Do(method string, in, out any) error {
	raw, err := legacyCallHost(method, in)
	if err != nil {
		return err
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func legacyCallHost(method string, payload any) (json.RawMessage, error) {
	legacyHostMu.RLock()
	hostPtr := legacyHostPtr
	legacyHostMu.RUnlock()
	if hostPtr == nil {
		return nil, fmt.Errorf("host API is unavailable")
	}
	if payload == nil {
		payload = struct{}{}
	}
	rawPayload, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return nil, fmt.Errorf("marshal host callback payload %s: %w", method, errMarshal)
	}
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))

	var response C.cliproxy_buffer
	var requestPtr *C.uint8_t
	if len(rawPayload) > 0 {
		cPayload := C.CBytes(rawPayload)
		if cPayload == nil {
			return nil, fmt.Errorf("allocate host callback payload %s", method)
		}
		defer C.free(cPayload)
		requestPtr = (*C.uint8_t)(cPayload)
	}
	callCode := C.call_host_api_with(
		(*C.cliproxy_host_api)(hostPtr),
		cMethod,
		(*C.uint8_t)(unsafe.Pointer(requestPtr)),
		C.size_t(len(rawPayload)),
		&response,
	)
	var rawResponse []byte
	if response.ptr != nil && response.len > 0 {
		rawResponse = C.GoBytes(response.ptr, C.int(response.len))
	}
	if response.ptr != nil {
		C.free_host_buffer_with((*C.cliproxy_host_api)(hostPtr), response.ptr, response.len)
	}
	if len(rawResponse) == 0 {
		return nil, fmt.Errorf("host callback %s returned no response, code=%d", method, int(callCode))
	}
	var env legacyEnvelope
	if errUnmarshal := json.Unmarshal(rawResponse, &env); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host callback envelope %s: %w", method, errUnmarshal)
	}
	if !env.OK {
		if env.Error != nil {
			return nil, env.Error
		}
		return nil, fmt.Errorf("host callback %s failed", method)
	}
	if callCode != 0 {
		return nil, fmt.Errorf("host callback %s returned code=%d", method, int(callCode))
	}
	return append(json.RawMessage(nil), env.Result...), nil
}

func initLegacy(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if host == nil || plugin == nil {
		return 1
	}
	legacyHostMu.Lock()
	legacyHostPtr = unsafe.Pointer(host)
	legacyHostMu.Unlock()
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host, plugin unsafe.Pointer) C.int {
	return C.int(initLegacy((*C.cliproxy_host_api)(host), (*C.cliproxy_plugin_api)(plugin)))
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil {
		writeLegacyResponse(response, legacyErrorEnvelope("invalid_method", "method is required"))
		return 1
	}
	var requestBytes []byte
	if request != nil && requestLen > 0 {
		requestBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	result, err := dispatchRPC(C.GoString(method), rpcRequest{raw: requestBytes}, legacyHostDoer{})
	if err != nil {
		var detail *pluginabi.Error
		code := "plugin_error"
		message := err.Error()
		if e, ok := err.(*pluginabi.Error); ok {
			detail = e
		}
		if detail != nil {
			code = detail.Code
			message = detail.Message
			raw, _ := json.Marshal(legacyEnvelope{OK: false, Error: detail})
			writeLegacyResponse(response, raw)
		} else {
			writeLegacyResponse(response, legacyErrorEnvelope(code, message))
		}
		return 1
	}
	if result == nil {
		result = struct{}{}
	}
	rawResult, errMarshal := json.Marshal(result)
	if errMarshal != nil {
		writeLegacyResponse(response, legacyErrorEnvelope("encode_failed", errMarshal.Error()))
		return 1
	}
	rawEnvelope, errEnv := json.Marshal(legacyEnvelope{OK: true, Result: rawResult})
	if errEnv != nil {
		writeLegacyResponse(response, legacyErrorEnvelope("encode_failed", errEnv.Error()))
		return 1
	}
	writeLegacyResponse(response, rawEnvelope)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, length C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
	_ = length
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	legacyHostMu.Lock()
	legacyHostPtr = nil
	legacyHostMu.Unlock()
	runtimeSingleton.shutdown()
}

func legacyErrorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(legacyEnvelope{OK: false, Error: pluginabi.NewError(code, message)})
	return raw
}

func writeLegacyResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
