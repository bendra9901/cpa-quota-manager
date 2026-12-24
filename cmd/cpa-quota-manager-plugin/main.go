// Command cpa-quota-manager-plugin is Quota Manager as a CLIProxyAPI plugin.
// It only translates between CLIProxyAPI's C interface and internal/plugin.
// Build it with scripts\build-windows.ps1 -Plugin (needs a C compiler).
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

extern int cpaqmCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cpaqmFree(void*, size_t);
extern void cpaqmShutdown(void);

static void fill_api(cliproxy_plugin_api* api) {
	api->abi_version = 1;
	api->call = cpaqmCall;
	api->free_buffer = cpaqmFree;
	api->shutdown = cpaqmShutdown;
}

static int call_host(const cliproxy_host_api* host, const char* method, const uint8_t* request, size_t len, cliproxy_buffer* response) {
	return host->call(host->host_ctx, method, request, len, response);
}

static void free_host(const cliproxy_host_api* host, cliproxy_buffer* b) {
	if (b->ptr != NULL && host->free_buffer != NULL) {
		host->free_buffer(b->ptr, b->len);
	}
}
*/
import "C"

import (
	"encoding/json"
	"sync/atomic"
	"unsafe"

	"cpa-quota-manager/internal/plugin"
)

// The host keeps its function table for the lifetime of the process.
var host atomic.Pointer[C.cliproxy_host_api]

var instance = plugin.New(hostLog)

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(h *C.cliproxy_host_api, api *C.cliproxy_plugin_api) C.int {
	if h == nil || api == nil || h.abi_version != 1 {
		return 1
	}
	host.Store(h)
	C.fill_api(api)
	return 0
}

//export cpaqmCall
func cpaqmCall(method *C.char, request *C.uint8_t, length C.size_t, response *C.cliproxy_buffer) C.int {
	if method == nil || response == nil {
		return 1
	}
	response.ptr, response.len = nil, 0
	name := C.GoString(method)
	var in []byte
	// The answer to a pick does not depend on the request: do not copy it.
	if name != plugin.MethodPick && request != nil && length > 0 {
		in = append(in, unsafe.Slice((*byte)(unsafe.Pointer(request)), int(length))...)
	}
	out := instance.Call(name, in)
	response.ptr, response.len = C.CBytes(out), C.size_t(len(out))
	return 0
}

//export cpaqmFree
func cpaqmFree(p unsafe.Pointer, _ C.size_t) { C.free(p) }

//export cpaqmShutdown
func cpaqmShutdown() { instance.Stop() }

// hostLog writes to CLIProxyAPI's log. Failing to do so is harmless.
func hostLog(level, msg string) {
	h := host.Load()
	if h == nil || h.call == nil {
		return
	}
	raw, err := json.Marshal(map[string]any{"level": level, "message": msg, "fields": map[string]string{"plugin_id": plugin.ID}})
	if err != nil {
		return
	}
	method, body := C.CString("host.log"), C.CBytes(raw)
	defer C.free(unsafe.Pointer(method))
	defer C.free(body)
	var response C.cliproxy_buffer
	C.call_host(h, method, (*C.uint8_t)(body), C.size_t(len(raw)), &response)
	C.free_host(h, &response)
}
