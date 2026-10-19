//go:build !with_nettest_image || !(amd64 || arm64)

package localregistry

// NettestTar is nil when the orchestrator was built without --tags with_nettest_image.
// The network troubleshooter's connectivity test will be unavailable until the
// tarball is baked in.
var NettestTar []byte
