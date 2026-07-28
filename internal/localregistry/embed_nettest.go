//go:build with_nettest_image

package localregistry

import _ "embed"

//go:embed images/nettest.tar
var NettestTar []byte
