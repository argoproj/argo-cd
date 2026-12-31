package endpoints

import (
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
)

// TestSortSubsets checks that SortSubsets orders subsets and ports the same way whatever the input
// order, which is what the diff normalization relies on. It also runs under GODEBUG=fips140=only,
// where the sort keys must not use MD5.
func TestSortSubsets(t *testing.T) {
	subset := func(ip string, ports ...int32) v1.EndpointSubset {
		s := v1.EndpointSubset{Addresses: []v1.EndpointAddress{{IP: ip}}}
		for _, p := range ports {
			s.Ports = append(s.Ports, v1.EndpointPort{Port: p})
		}
		return s
	}

	a := []v1.EndpointSubset{subset("10.0.0.1", 80, 443), subset("10.0.0.2", 8080)}
	b := []v1.EndpointSubset{subset("10.0.0.2", 8080), subset("10.0.0.1", 443, 80)}

	assert.Equal(t, SortSubsets(a), SortSubsets(b))
}
