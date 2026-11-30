package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct { void *ptr; size_t len; } cpa_buffer;
typedef struct {
    uint32_t abi_version;
    void *context;
    int (*call)(void *, const char *, const uint8_t *, size_t, cpa_buffer *);
    void (*free_buffer)(void *, size_t);
} cpa_host;
typedef struct {
    uint32_t abi_version;
    int (*call)(char *, uint8_t *, size_t, cpa_buffer *);
    void (*free_buffer)(void *, size_t);
    void (*shutdown)(void);
} cpa_plugin;

extern int comboCall(char *, uint8_t *, size_t, cpa_buffer *);
extern void comboFree(void *, size_t);
extern void comboShutdown(void);

static cpa_host host_api;
static int init_api(const cpa_host *host, cpa_plugin *plugin, uint32_t version) {
    if (!host || !plugin || host->abi_version != version || !host->call || !host->free_buffer) return 1;
    host_api = *host;
    plugin->abi_version = version;
    plugin->call = comboCall;
    plugin->free_buffer = comboFree;
    plugin->shutdown = comboShutdown;
    return 0;
}
static int host_call(const char *method, const uint8_t *data, size_t size, cpa_buffer *resp) {
    return host_api.call(host_api.context, method, data, size, resp);
}
static void host_free(cpa_buffer resp) { host_api.free_buffer(resp.ptr, resp.len); }
*/
import "C"

import (
	"encoding/json"
	"errors"
	"math"
	"runtime"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cpa_host, plugin *C.cpa_plugin) C.int {
	return C.init_api(host, plugin, C.uint32_t(pluginabi.ABIVersion))
}

//export comboCall
func comboCall(method *C.char, data *C.uint8_t, size C.size_t, resp *C.cpa_buffer) (code C.int) {
	if resp == nil {
		return 1
	}
	*resp = C.cpa_buffer{}
	defer func() {
		if recover() != nil {
			output(resp, nil, &rpcError{Code: "plugin_error", Message: "plugin operation failed", HTTPStatus: 500})
		}
	}()
	if method == nil || size > math.MaxInt32 || (data == nil && size != 0) {
		output(resp, nil, &rpcError{Code: "invalid_request", Message: "invalid native request", HTTPStatus: 400})
		return 0
	}
	result, err := app.handle(C.GoString(method), C.GoBytes(unsafe.Pointer(data), C.int(size)))
	output(resp, result, err)
	return 0
}

func output(resp *C.cpa_buffer, result any, err error) {
	env := struct {
		OK     bool      `json:"ok"`
		Result any       `json:"result,omitempty"`
		Error  *rpcError `json:"error,omitempty"`
	}{OK: err == nil, Result: result}
	if err != nil {
		env.Result = nil
		if !errors.As(err, &env.Error) {
			env.Error = &rpcError{Code: "plugin_error", Message: err.Error(), HTTPStatus: 500}
		}
	}
	data, e := json.Marshal(env)
	if e != nil {
		data = []byte(`{"ok":false,"error":{"code":"plugin_error","message":"could not encode response","http_status":500}}`)
	}
	resp.ptr = C.CBytes(data)
	resp.len = C.size_t(len(data))
}

//export comboFree
func comboFree(ptr unsafe.Pointer, _ C.size_t) { C.free(ptr) }

//export comboShutdown
func comboShutdown() { app.drain() }

func nativeCall(method string, request, result any) error {
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	name := C.CString(method)
	defer C.free(unsafe.Pointer(name))
	var resp C.cpa_buffer
	code := C.host_call(name, (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(data))), C.size_t(len(data)), &resp)
	runtime.KeepAlive(data)
	if resp.ptr != nil {
		defer C.host_free(resp)
	}
	if resp.ptr == nil || resp.len == 0 || resp.len > math.MaxInt32 {
		return errors.New("host returned no valid response")
	}
	var env struct {
		OK     bool
		Result json.RawMessage
		Error  *rpcError
	}
	if err = json.Unmarshal(C.GoBytes(resp.ptr, C.int(resp.len)), &env); err != nil {
		return errors.New("invalid host response")
	}
	if !env.OK && env.Error != nil {
		return env.Error
	}
	if !env.OK || code != 0 {
		return errors.New("host operation failed")
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(env.Result, result)
}
