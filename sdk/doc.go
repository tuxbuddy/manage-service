// Package tuxbuddy provides read-only Manage clients and host preflight checks.
//
// Use rpc.NewClient with NNS for service-to-service calls. NewClient is the
// HTTPS client for external tools. Both implement Observer. Create one client
// per upstream, reuse it concurrently, and pass a request-scoped context.
//
// An observation records admission and heartbeat evidence. It never proves
// that a particular image is running or authorizes a deployment.
package tuxbuddy
