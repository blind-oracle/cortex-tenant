package main

import (
	"strings"
	"testing"

	"github.com/grafana/loki/pkg/push"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
	"github.com/stretchr/testify/assert"
)

func Test_validateTenantID(t *testing.T) {
	valid := []string{
		"a",
		"tenant-1",
		"Tenant_1.foo",
		"!-_.*'()",
		"...",
		".a",
		strings.Repeat("a", maxTenantIDLength),
	}

	for _, id := range valid {
		assert.NoError(t, validateTenantID(id), id)
	}

	invalid := []string{
		"",
		".",
		"..",
		strings.Repeat("a", maxTenantIDLength+1),
		"a|b",
		"a/b",
		"../etc",
		"a b",
		"a:b",
		"a\r\nb",
		"a\x00b",
		"a\tb",
		"tenänt",
		"a@b",
	}

	for _, id := range invalid {
		assert.Error(t, validateTenantID(id), "%q", id)
	}
}

func Test_validateTenantIDChars(t *testing.T) {
	// Unlike validateTenantID, empty and dots-only values are fine for a prefix
	assert.NoError(t, validateTenantIDChars(""))
	assert.NoError(t, validateTenantIDChars("."))
	assert.Error(t, validateTenantIDChars("a/"))
	assert.Error(t, validateTenantIDChars(strings.Repeat("a", maxTenantIDLength+1)))
}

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

	loki := []push.LabelAdapter{{Name: "second", Value: "2"}, {Name: "first", Value: ""}}
	tenant, idx = findTenantLokiLabels(list, loki)
	assert.Equal(t, "2", tenant)
	assert.Equal(t, 0, idx)

	_, idx = findTenantLokiLabels(list, nil)
	assert.Equal(t, -1, idx)

	assert.Equal(t, "3", findTenantLabelSet(list, labels.FromStrings("first", "3", "second", "2")))
	assert.Equal(t, "2", findTenantLabelSet(list, labels.FromStrings("second", "2")))
	assert.Empty(t, findTenantLabelSet(list, labels.FromStrings("a", "1")))
}

func FuzzValidateTenantID(f *testing.F) {
	for _, s := range []string{"", ".", "..", "a", "a|b", "tenänt"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, id string) {
		if validateTenantID(id) != nil {
			return
		}

		// A valid tenant ID must be safe to use as an HTTP header value and a path segment
		assert.LessOrEqual(t, len(id), maxTenantIDLength)
		assert.NotContains(t, id, "/")
		assert.NotContains(t, id, "|")
		assert.NotEqual(t, "..", id)

		for i := 0; i < len(id); i++ {
			assert.True(t, id[i] > ' ' && id[i] < 0x7f, "%q", id)
		}
	})
}
