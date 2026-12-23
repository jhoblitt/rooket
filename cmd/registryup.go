package cmd

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/jhoblitt/rooket/internal/registry"
)

// registryProbeLimit bounds the wait for a VM cluster's registry to answer.
// Tests shorten it.
var registryProbeLimit = 3 * time.Second

// registryUp reports whether the registry of cluster name is up on host port
// port.
//
// A kind cluster's registry is a container of this run's engine, which must
// be running and publish the port. A VM cluster's is a container in its VM,
// which no host engine sees, reached through the port the VM forwards: it is
// up when the cluster's own VM is running and the registry answers through
// that port. While the VM is not running the port is not the cluster's, so
// nothing is sent to it.
func registryUp(out io.Writer, name string, port int) bool {
	if !isVM(name) {
		return registryRunningWithPort(out, containerEngine, registry.ContainerName(name), port)
	}
	if running, err := vmRunning(out, name); err != nil || !running {
		return false
	}
	return registryAnswers(port)
}

// registryAnswers reports whether the distribution API's base endpoint on
// 127.0.0.1:port answers 200 within registryProbeLimit. A proxy or a redirect
// would carry the question to another host than the one asked about, so
// neither is used.
func registryAnswers(port int) bool {
	client := &http.Client{
		Timeout: registryProbeLimit,
		// A Transport's zero Proxy is no proxy. Without keep-alives the
		// connection closes with the response, instead of idling in a
		// transport nothing will use again.
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/v2/", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
