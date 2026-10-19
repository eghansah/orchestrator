//go:build with_meshrouterd_image

package localregistry

import _ "embed"

// Each architecture embeds its own image build; see images/README.md.
//
//go:embed images/amd64/meshrouterd.tar
var MeshrouterdTar []byte
