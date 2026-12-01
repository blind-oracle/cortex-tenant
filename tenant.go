package main

import (
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
)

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
