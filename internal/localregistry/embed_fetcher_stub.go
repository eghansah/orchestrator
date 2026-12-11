//go:build !with_fetcher_image || !(amd64 || arm64)

package localregistry

// SecretFetcherTar is nil when the orchestrator was built without --tags
// with_fetcher_image. Workload secrets cannot be delivered by such a node.
var SecretFetcherTar []byte
