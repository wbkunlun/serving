/*
Copyright 2026 The Knative Authors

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

package autoscaling

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	nv1alpha1 "knative.dev/networking/pkg/apis/networking/v1alpha1"
	fakenetworkingclient "knative.dev/networking/pkg/client/injection/client/fake"
	serverlessserviceinformer "knative.dev/networking/pkg/client/injection/informers/networking/v1alpha1/serverlessservice"
	_ "knative.dev/networking/pkg/client/injection/informers/networking/v1alpha1/serverlessservice/fake"
	nroot "knative.dev/networking/pkg/apis/networking"
	rtesting "knative.dev/pkg/reconciler/testing"
	asv1alpha1 "knative.dev/serving/pkg/apis/autoscaling/v1alpha1"
	aresources "knative.dev/serving/pkg/reconciler/autoscaling/resources"
)

// TestReconcileSKSCopiesContractionAnnotation covers the B2 gap found on SIT:
// the PA→SKS annotation copy only happened at Create, so an SKS that predates
// the contraction opt-in never learned it and its private Service was never
// contracted. ReconcileSKS must copy exactly that annotation on update.
func TestReconcileSKSCopiesContractionAnnotation(t *testing.T) {
	const (
		ns   = "test-ns"
		name = "rev-sks"
	)
	key := nroot.GroupName + "/service-contraction"
	ctx, _ := rtesting.SetupFakeContext(t)
	c := fakenetworkingclient.Get(ctx)

	pa := &asv1alpha1.PodAutoscaler{ObjectMeta: metav1.ObjectMeta{
		Name:        name,
		Namespace:   ns,
		Annotations: map[string]string{key: "enabled"},
	}}
	existing := aresources.MakeSKS(pa, nv1alpha1.SKSOperationModeProxy, 1)
	delete(existing.Annotations, key) // pre-upgrade shape

	informer := serverlessserviceinformer.Get(ctx)
	if err := c.Tracker().Add(existing); err != nil {
		t.Fatal("seeding SKS:", err)
	}
	if err := informer.Informer().GetIndexer().Add(existing); err != nil {
		t.Fatal("indexing SKS:", err)
	}

	base := &Base{NetworkingClient: c, SKSLister: informer.Lister()}
	if _, err := base.ReconcileSKS(ctx, pa, nv1alpha1.SKSOperationModeProxy, 1); err != nil {
		t.Fatal("ReconcileSKS:", err)
	}

	got, err := c.NetworkingV1alpha1().ServerlessServices(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal("getting SKS:", err)
	}
	if got.Annotations[key] != "enabled" {
		t.Errorf("contraction annotation = %q, want enabled", got.Annotations[key])
	}
}
