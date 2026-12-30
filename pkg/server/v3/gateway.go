// Copyright 2018 Envoyproxy Authors
//
//   Licensed under the Apache License, Version 2.0 (the "License");
//   you may not use this file except in compliance with the License.
//   You may obtain a copy of the License at
//
//       http://www.apache.org/licenses/LICENSE-2.0
//
//   Unless required by applicable law or agreed to in writing, software
//   distributed under the License is distributed on an "AS IS" BASIS,
//   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//   See the License for the specific language governing permissions and
//   limitations under the License.

package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"

	"google.golang.org/protobuf/encoding/protojson"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
)

// DefaultHTTPGatewayMaxRequestBodyBytes is the default upper bound on the
// size of a discovery request body accepted by HTTPGateway.
const DefaultHTTPGatewayMaxRequestBodyBytes int64 = 4 << 20 // 4 MiB

// HTTPGateway is a custom implementation of [gRPC gateway](https://github.com/grpc-ecosystem/grpc-gateway)
// specialized to Envoy xDS API.
//
// WARNING: HTTPGateway performs no authentication or authorization and
// serves every discovery type, including secrets
// (resource.FetchSecrets), to any caller that can reach it. The node ID in
// a request is self-asserted and is not bound to the caller's identity.
// Embedders must place the gateway behind authentication and TLS (for
// example mTLS with peer-identity checks in the server callbacks) before
// exposing it to untrusted clients.
type HTTPGateway struct {
	// Server is the underlying gRPC server
	Server Server

	// MaxRequestBodyBytes bounds how many bytes of a request body are
	// retained before JSON parsing. Bodies larger than this are rejected
	// with 413 Request Entity Too Large. If <= 0,
	// DefaultHTTPGatewayMaxRequestBodyBytes is used.
	MaxRequestBodyBytes int64
}

func (h *HTTPGateway) ServeHTTP(req *http.Request) ([]byte, int, error) {
	p := path.Clean(req.URL.Path)

	typeURL := ""
	switch p {
	case resource.FetchEndpoints:
		typeURL = resource.EndpointType
	case resource.FetchClusters:
		typeURL = resource.ClusterType
	case resource.FetchListeners:
		typeURL = resource.ListenerType
	case resource.FetchRoutes:
		typeURL = resource.RouteType
	case resource.FetchScopedRoutes:
		typeURL = resource.ScopedRouteType
	case resource.FetchSecrets:
		typeURL = resource.SecretType
	case resource.FetchRuntimes:
		typeURL = resource.RuntimeType
	case resource.FetchExtensionConfigs:
		typeURL = resource.ExtensionConfigType
	default:
		return nil, http.StatusNotFound, errors.New("no endpoint")
	}

	if req.Body == nil {
		return nil, http.StatusBadRequest, errors.New("empty body")
	}

	maxBody := h.MaxRequestBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultHTTPGatewayMaxRequestBodyBytes
	}
	// Read at most maxBody+1 bytes so an oversized body is rejected
	// without retaining it in full.
	body, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("cannot read body")
	}
	if int64(len(body)) > maxBody {
		return nil, http.StatusRequestEntityTooLarge, errors.New("request body too large")
	}

	// parse as JSON
	out := &discovery.DiscoveryRequest{}
	err = protojson.Unmarshal(body, out)
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("cannot parse JSON body: %w", err)
	}
	out.TypeUrl = typeURL

	// fetch results
	res, err := h.Server.Fetch(req.Context(), out)
	if err != nil {
		// SkipFetchErrors will return a 304 which will signify to the envoy client that
		// it is already at the latest version; all other errors will 500 with a message.
		var skip *types.SkipFetchError
		if ok := errors.As(err, &skip); ok {
			return nil, http.StatusNotModified, nil
		}
		return nil, http.StatusInternalServerError, fmt.Errorf("fetch error: %w", err)
	}

	b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(res)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("marshal error: %w", err)
	}

	return b, http.StatusOK, nil
}
