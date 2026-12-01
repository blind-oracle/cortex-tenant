package main

import (
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
	"github.com/stretchr/testify/assert"
)

func Test_findTenant(t *testing.T) {
	list := []string{"first", "second"}

	prom := []prompb.Label{{Name: "a", Value: "1"}, {Name: "second", Value: "2"}, {Name: "first", Value: "3"}}
	tenant, idx := findTenantPromLabels(list, prom)
	assert.Equal(t, "3", tenant)
	assert.Equal(t, 2, idx)

	tenant, idx = findTenantPromLabels(list, prom[:2])
	assert.Equal(t, "2", tenant)
	assert.Equal(t, 1, idx)

	tenant, idx = findTenantPromLabels(list, prom[:1])
	assert.Empty(t, tenant)
	assert.Equal(t, -1, idx)

	assert.Equal(t, "3", findTenantLabelSet(list, labels.FromStrings("first", "3", "second", "2")))
	assert.Equal(t, "2", findTenantLabelSet(list, labels.FromStrings("second", "2")))
	assert.Empty(t, findTenantLabelSet(list, labels.FromStrings("a", "1")))
}
