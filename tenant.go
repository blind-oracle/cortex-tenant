package main

import (
	"errors"
	"fmt"

	"github.com/grafana/loki/pkg/push"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
)

// maxTenantIDLength is the maximum tenant ID length accepted by Cortex, Mimir and Loki.
const maxTenantIDLength = 150

// isTenantIDChar reports whether c is allowed in a tenant ID.
// See https://grafana.com/docs/mimir/latest/configure/about-tenant-ids/
func isTenantIDChar(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}

	switch c {
	case '!', '-', '_', '.', '*', '\'', '(', ')':
		return true
	}

	return false
}

// validateTenantIDChars checks that s is not too long and only has allowed characters.
func validateTenantIDChars(s string) error {
	if len(s) > maxTenantIDLength {
		return fmt.Errorf("tenant ID is too long: %d characters, max %d", len(s), maxTenantIDLength)
	}

	for i := 0; i < len(s); i++ {
		if !isTenantIDChar(s[i]) {
			return fmt.Errorf("tenant ID %q contains unsupported character %q at position %d", s, s[i], i)
		}
	}

	return nil
}

// validateTenantID checks that the tenant ID would be accepted by Cortex, Mimir and Loki.
// It mirrors github.com/grafana/dskit/tenant.ValidTenantID.
func validateTenantID(id string) error {
	if id == "" {
		return errors.New("tenant ID is empty")
	}

	if id == "." || id == ".." {
		return fmt.Errorf("tenant ID %q is not allowed", id)
	}

	return validateTenantIDChars(id)
}

// findTenantPromLabels returns the value and the index of the first label from labelList
// (in configuration order) that is present in lbls with a non-empty value.
// The index is -1 if none was found.
func findTenantPromLabels(labelList []string, lbls []prompb.Label) (string, int) {
	for _, name := range labelList {
		for i, l := range lbls {
			if l.Name == name && l.Value != "" {
				return l.Value, i
			}
		}
	}

	return "", -1
}

// findTenantLokiLabels is the same as findTenantPromLabels, but for Loki labels.
func findTenantLokiLabels(labelList []string, lbls []push.LabelAdapter) (string, int) {
	for _, name := range labelList {
		for i, l := range lbls {
			if l.Name == name && l.Value != "" {
				return l.Value, i
			}
		}
	}

	return "", -1
}

// findTenantLabelSet returns the value of the first label from labelList
// (in configuration order) that is present in lbls with a non-empty value.
func findTenantLabelSet(labelList []string, lbls labels.Labels) string {
	for _, name := range labelList {
		if v := lbls.Get(name); v != "" {
			return v
		}
	}

	return ""
}
