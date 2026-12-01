package main

import (
	"strings"
	"testing"
)

func TestEvaluationManifestRequiresReviewedSourcesAndExplicitScope(t *testing.T) {
	const sample = `{"shops":[{"shop_id":"shop-fixture","cutoff":"2026-09-01","documents":[{"group_id":"group-fixture","file_sha256":["0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"],"label":{"pages":[{"document_number":{"state":"found","text":"P-1"}}],"state":"ready_for_review"}}]}]}`
	manifest, err := readEvaluationManifest(strings.NewReader(sample))
	if err != nil || len(manifest.Shops) != 1 || len(manifest.Shops[0].Documents) != 1 {
		t.Fatalf("reviewed case rejected: %v", err)
	}
	for _, input := range []string{
		strings.Replace(sample, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "unverified", 1),
		strings.Replace(sample, `"pages":[{"document_number":{"state":"found","text":"P-1"}}],`, "", 1),
		strings.Replace(sample, "2026-09-01", "October", 1),
		strings.Replace(sample, `"group_id":`, `"blob_url":`, 1),
		sample + "{}",
	} {
		if _, err := readEvaluationManifest(strings.NewReader(input)); err == nil {
			t.Fatal("accepted a manifest without a valid reviewed source and scope")
		}
	}
}
