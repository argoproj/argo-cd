package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewClient_MalformedProxyURL(t *testing.T) {
	for _, proxyURL := range []string{
		"socks5://user:secret@127.0.0.1:bad",     // invalid port
		"socks5://user:secret%zz@127.0.0.1:1080", // invalid escape in the password
	} {
		_, _, err := newClient("ssh://git@github.com/argoproj/argo-cd.git", false, NopCreds{}, proxyURL, "")
		require.ErrorContains(t, err, "the proxy URL could not be parsed")
		assert.NotContains(t, err.Error(), "secret", "the proxy password must not appear in errors")
	}
}
