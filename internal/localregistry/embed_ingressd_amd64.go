//go:build with_ingressd_image

package localregistry

import _ "embed"

// Each architecture embeds its own image build; see images/README.md.
//
//go:embed images/amd64/ingressd.tar
var IngressdTar []byte
