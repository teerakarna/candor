/*
Copyright 2026 Albert Asawaroengchai.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package utils_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The manager image is pinned to a tag such as candor-dev:latest by kustomize,
// and Kubernetes defaults the pull policy for such a tag to Always, which
// ignores an image that `kind load docker-image` already put on the node. The
// manifest therefore has to name the policy itself (#202).
func TestManagerContainerNamesItsImagePullPolicy(t *testing.T) {
	path := filepath.Join("..", "..", "config", "manager", "manager.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	var manifest struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Name            string `json:"name"`
						ImagePullPolicy string `json:"imagePullPolicy"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	// The file holds the Namespace first and the Deployment second.
	var found bool
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var kind struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal([]byte(doc), &kind); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if kind.Kind != "Deployment" {
			continue
		}
		if err := yaml.Unmarshal([]byte(doc), &manifest); err != nil {
			t.Fatalf("parse the deployment in %s: %v", path, err)
		}
		found = true
		break
	}
	if !found {
		t.Fatalf("%s has no Deployment", path)
	}

	for _, container := range manifest.Spec.Template.Spec.Containers {
		if container.Name != "manager" {
			continue
		}
		if container.ImagePullPolicy != "IfNotPresent" {
			t.Errorf("manager imagePullPolicy = %q, want IfNotPresent so a loaded image is used", container.ImagePullPolicy)
		}
		return
	}
	t.Fatal("the manager deployment has no manager container")
}
