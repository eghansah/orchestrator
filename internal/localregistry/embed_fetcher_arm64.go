//go:build with_fetcher_image

package localregistry

import _ "embed"

// Each architecture embeds its own image build; see images/README.md.
//
//go:embed images/arm64/secret-fetcher.tar
var SecretFetcherTar []byte
