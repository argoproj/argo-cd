package expression

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestExpr(t *testing.T) {
	t.Parallel()
	namespaces := []string{
		"teams",
		"time",
		"repo",
		"strings",
	}

	for _, ns := range namespaces {
		helpers := Spawn(nil, nil, nil)
		_, hasNamespace := helpers[ns]
		assert.True(t, hasNamespace)
	}
}
