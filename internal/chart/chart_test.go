// Package chart checks that both ways to install the tool give the same result.
package chart

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const namespace = "tyk-sre-tool-system"

func TestChartMatchesManifests(t *testing.T) {
	t.Parallel()

	manifests := render(t, exec.CommandContext(t.Context(), "kubectl", "kustomize", "../../config"))
	chart := render(t, exec.CommandContext(t.Context(), "helm", "template", "tyk-sre-tool",
		"../../charts/tyk-sre-tool", "--include-crds", "--namespace", namespace))

	delete(manifests, "Namespace/"+namespace)

	if diff := cmp.Diff(manifests, chart); diff != "" {
		t.Errorf("config and chart differ (-config +chart):\n%s", diff)
	}
}

func render(t *testing.T, command *exec.Cmd) map[string]map[string]any {
	t.Helper()

	if errors.Is(command.Err, exec.ErrNotFound) {
		t.Skip(command.Err)
	}

	output, err := command.Output()
	if err != nil {
		t.Fatalf("%s: %v", command, err)
	}

	objects := map[string]map[string]any{}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), len(output))

	for {
		object := unstructured.Unstructured{}

		err := decoder.Decode(&object.Object)
		if errors.Is(err, io.EOF) {
			return objects
		}

		if err != nil {
			t.Fatalf("read output of %s: %v", command, err)
		}

		if len(object.Object) > 0 {
			object.SetLabels(nil)
			objects[object.GetKind()+"/"+object.GetName()] = object.Object
		}
	}
}
