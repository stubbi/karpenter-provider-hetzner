package v1_test

import (
	"os"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
)

// The CEL rule on spec.labels spells the provider's keys out, since a
// kubebuilder marker cannot refer to Go constants. Keep it naming exactly
// ProviderServerLabels, so a key added there is refused at admission too.
// TestCRD_LabelsAdmission checks that the API server enforces it.
func TestCRD_LabelsRuleNamesTheProviderKeys(t *testing.T) {
	raw, err := os.ReadFile(shippedCRDPath)
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	rules := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["labels"].XValidations
	if len(rules) != 1 {
		t.Fatalf("spec.labels has %d validation rules, want 1", len(rules))
	}
	quoted := make([]string, 0, len(apiv1.ProviderServerLabels))
	for _, k := range apiv1.ProviderServerLabels {
		quoted = append(quoted, "'"+k+"'")
	}
	want := "!self.exists(k, k in [" + strings.Join(quoted, ",") + "])"
	if rules[0].Rule != want {
		t.Errorf("spec.labels rule is\n  %s\nwant\n  %s", rules[0].Rule, want)
	}
	for _, k := range apiv1.ProviderServerLabels {
		if !strings.Contains(rules[0].Message, k) {
			t.Errorf("the rule's message does not name %s: %q", k, rules[0].Message)
		}
	}
}

func TestIsProviderServerLabel(t *testing.T) {
	for _, k := range apiv1.ProviderServerLabels {
		if !apiv1.IsProviderServerLabel(k) {
			t.Errorf("IsProviderServerLabel(%q) = false", k)
		}
	}
	for _, k := range []string{"env", "karpenter.sh/team", "karpenter.sh/node", "karpenter.sh/nodepool2", ""} {
		if apiv1.IsProviderServerLabel(k) {
			t.Errorf("IsProviderServerLabel(%q) = true", k)
		}
	}
}
