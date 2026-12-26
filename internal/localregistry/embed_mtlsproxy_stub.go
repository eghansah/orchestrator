//go:build !with_mtlsproxy_image || !(amd64 || arm64)

package localregistry

// MtlsProxyTar is nil when the orchestrator was built without --tags
// with_mtlsproxy_image. Workload mTLS cannot run on such a node.
var MtlsProxyTar []byte
