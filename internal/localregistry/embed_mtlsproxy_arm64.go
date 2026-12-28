//go:build with_mtlsproxy_image

package localregistry

import _ "embed"

// Each architecture embeds its own image build; see images/README.md.
//
//go:embed images/arm64/mtlsproxy.tar
var MtlsProxyTar []byte
