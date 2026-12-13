package runtime

import (
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// One pooled gRPC client serves local runtime operations; never use it for traffic stats, whose
// unlocked StatsLastValues a second reader would corrupt, so the traffic poll keeps its own client.
var (
	localAPIMu      sync.Mutex
	localAPIPort    int
	localAPIProcess *xray.Process
	localAPIClient  *xray.XrayAPI
)

// localAPIForPort returns the pooled client for port without process binding (used by port-only tests).
func localAPIForPort(port int) (*xray.XrayAPI, error) {
	return localAPIForProcess(port, nil)
}

// localAPIForProcess returns the pooled client bound to (port, process), replacing it when the port
// or owning process changes; callers must not close it.
func localAPIForProcess(port int, process *xray.Process) (*xray.XrayAPI, error) {
	if process != nil && process.Retired() {
		return nil, xray.ErrXrayNotRunning
	}
	localAPIMu.Lock()
	var stale *xray.XrayAPI
	var closeFull bool
	if localAPIClient != nil {
		if localAPIPort == port && localAPIProcess == process {
			api := localAPIClient
			localAPIMu.Unlock()
			return api, nil
		}
		stale = localAPIClient
		closeFull = localAPIProcess == nil
		localAPIClient = nil
		localAPIPort = 0
		localAPIProcess = nil
	}
	localAPIMu.Unlock()
	if stale != nil {
		if closeFull {
			stale.Close()
		} else {
			stale.CloseConn()
		}
	}

	api := &xray.XrayAPI{}
	if err := api.InitForProcess(port, process); err != nil {
		return nil, err
	}
	localAPIMu.Lock()
	if process != nil && process.Retired() {
		localAPIMu.Unlock()
		api.CloseConn()
		return nil, xray.ErrXrayNotRunning
	}
	if localAPIClient != nil {
		if localAPIPort == port && localAPIProcess == process {
			existing := localAPIClient
			localAPIMu.Unlock()
			api.CloseConn()
			return existing, nil
		}
		prev := localAPIClient
		prevFull := localAPIProcess == nil
		localAPIClient = api
		localAPIPort = port
		localAPIProcess = process
		localAPIMu.Unlock()
		if prevFull {
			prev.Close()
		} else {
			prev.CloseConn()
		}
		return api, nil
	}
	localAPIClient = api
	localAPIPort = port
	localAPIProcess = process
	localAPIMu.Unlock()
	return api, nil
}

// RetireLocalAPI closes the pooled transport for process without racing concurrent RPC readers.
func RetireLocalAPI(process *xray.Process) {
	localAPIMu.Lock()
	if localAPIClient == nil || (process != nil && localAPIProcess != process) {
		localAPIMu.Unlock()
		return
	}
	api := localAPIClient
	localAPIClient = nil
	localAPIPort = 0
	localAPIProcess = nil
	localAPIMu.Unlock()
	api.CloseConn()
}

// evictLocalAPIClient closes the pooled client so the next call dials a fresh connection, unless
// another call already replaced the one that failed.
func evictLocalAPIClient(api *xray.XrayAPI) {
	localAPIMu.Lock()
	if localAPIClient != api {
		localAPIMu.Unlock()
		return
	}
	localAPIClient = nil
	localAPIPort = 0
	localAPIProcess = nil
	localAPIMu.Unlock()
	api.Close()
}
