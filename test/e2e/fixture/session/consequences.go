package session

import (
	"net/url"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/test/e2e/fixture"
)

// Consequences implements the "then" part of given/when/then for session/logout tests.
type Consequences struct {
	context *Context
	actions *Actions
}

// ActionShouldSucceed asserts that the last action completed without error.
func (c *Consequences) ActionShouldSucceed() *Consequences {
	c.context.T().Helper()
	if c.actions.lastError != nil {
		c.context.T().Errorf("expected action to succeed, got error: %v", c.actions.lastError)
	}
	return c
}

// ActionShouldFail asserts that the last action returned an error and passes
// it to the callback for further inspection.
func (c *Consequences) ActionShouldFail(block func(err error)) *Consequences {
	c.context.T().Helper()
	if c.actions.lastError == nil {
		c.context.T().Error("expected action to fail, but it succeeded")
		return c
	}
	block(c.actions.lastError)
	return c
}

// AndCLIOutput passes the CLI output and error from the last action to the
// callback for custom assertions.
func (c *Consequences) AndCLIOutput(block func(output string, err error)) *Consequences {
	c.context.T().Helper()
	block(c.actions.lastOutput, c.actions.lastError)
	return c
}

// RedirectedToProviderLogout asserts that the last browser logout sent the user to the
// provider's end_session_endpoint, with the named token as hint and Argo CD as the way back.
func (c *Consequences) RedirectedToProviderLogout(tokenName string) *Consequences {
	t := c.context.T()
	t.Helper()
	require.NoError(t, c.actions.lastError)
	location, err := url.Parse(c.actions.lastRedirect)
	require.NoError(t, err)
	query := location.Query()
	location.RawQuery = ""
	assert.Equal(t, endSessionEndpoint(), location.String())
	assert.Equal(t, c.actions.getTokenStore()[tokenName], query.Get("id_token_hint"))
	assert.Equal(t, "http://"+fixture.GetApiServerAddress(), query.Get("post_logout_redirect_uri"))
	return c
}

// RedirectedToArgoCD asserts that the last browser logout sent the user straight back to Argo CD.
func (c *Consequences) RedirectedToArgoCD() *Consequences {
	t := c.context.T()
	t.Helper()
	require.NoError(t, c.actions.lastError)
	assert.Equal(t, "http://"+fixture.GetApiServerAddress(), c.actions.lastRedirect)
	return c
}

// Given returns the Context to allow chaining back to setup.
func (c *Consequences) Given() *Context {
	return c.context
}

// When returns the Actions to allow chaining back to actions.
func (c *Consequences) When() *Actions {
	time.Sleep(fixture.WhenThenSleepInterval)
	return c.actions
}
