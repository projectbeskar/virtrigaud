//go:build virtrigaud_dev && linux

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package replay

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
)

// imageServer serves the workload's golden image on the loopback.
type imageServer struct {
	// url is the image's URL.
	url string
	// sources is the image source allow-list that admits url.
	sources []config.ImageSource
	stop    func()
}

// serveImageAt serves img at u (http://127.0.0.1:<port>/img/golden.raw;
// port 0 takes a free port, reported in the server's url) until stop. The
// workload records the URL; the checker serves the same image at the same
// address, so that a create delivered again can fetch it.
func serveImageAt(u string, img []byte) (*imageServer, error) {
	pu, err := url.Parse(u)
	if err != nil || pu.Scheme != "http" || pu.Path != imagePath+imageName {
		return nil, fmt.Errorf("image source %q: not http://<loopback>:<port>%s%s", u, imagePath, imageName)
	}
	host, _, err := net.SplitHostPort(pu.Host)
	if err != nil {
		return nil, fmt.Errorf("image source %q: %w", u, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("image source %q: the host must be a loopback address", u)
	}
	lis, err := net.Listen("tcp", pu.Host)
	if err != nil {
		return nil, fmt.Errorf("image server at %s: %w", pu.Host, err)
	}
	_, portStr, _ := net.SplitHostPort(lis.Addr().String())
	port, _ := strconv.Atoi(portStr)
	mux := http.NewServeMux()
	mux.HandleFunc(imagePath+imageName, func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Length", strconv.Itoa(len(img)))
		_, _ = rw.Write(img)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: callTimeout}
	done := make(chan struct{})
	go func() {
		// Serve returns when stop shuts the server down.
		_ = srv.Serve(lis)
		close(done)
	}()
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-done
	}
	return &imageServer{
		url: "http://" + lis.Addr().String() + imagePath + imageName,
		sources: []config.ImageSource{{ID: sourceID, Scheme: "http", Host: host, Port: port, PathPrefix: imagePath,
			AllowedCIDRs: []string{host + "/32"}}},
		stop: stop,
	}, nil
}
