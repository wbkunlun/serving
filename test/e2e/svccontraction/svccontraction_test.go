//go:build e2e
// +build e2e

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

// Package svccontraction exercises the object-level Service contraction
// switches: Route placeholder Services (B1) and the SKS private Service (B2).
//
// These are the only tests that prove the switches work in a live cluster.
// Unit tests cover the reconciler decisions, but they cannot show that
// scale-to-zero keeps working once the private Service is gone, nor that the
// EndpointSlices kube-proxy reads are actually produced.
package svccontraction

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	pkgTest "knative.dev/pkg/test"
	"knative.dev/pkg/test/spoof"
	"knative.dev/serving/pkg/apis/serving"
	"knative.dev/serving/pkg/networking"
	revisionresourcenames "knative.dev/serving/pkg/reconciler/revision/resources/names"
	sksresourcenames "knative.dev/serving/pkg/reconciler/serverlessservice/resources/names"
	rtesting "knative.dev/serving/pkg/testing/v1"
	"knative.dev/serving/test"
	"knative.dev/serving/test/e2e"
	v1test "knative.dev/serving/test/v1"
)

const (
	pollInterval = time.Second
	pollTimeout  = 2 * time.Minute
)

// TestRoutePlaceholderDefault is the control group: without the opt-out
// annotation the placeholder Service must still be created. It pins the
// meaning of TestRoutePlaceholderOptOut — if this test ever fails, the opt-out
// test proves nothing.
func TestRoutePlaceholderDefault(t *testing.T) {
	t.Parallel()

	clients := e2e.Setup(t)
	names := test.ResourceNames{
		Service: test.ObjectNameForTest(t),
		Image:   test.HelloWorld,
	}
	test.EnsureTearDown(t, clients, &names)

	resources, err := v1test.CreateServiceReady(t, clients, &names)
	if err != nil {
		t.Fatalf("Failed to create Service: %v", err)
	}

	svc, err := clients.KubeClient.CoreV1().Services(test.ServingFlags.TestNamespace).Get(
		context.Background(), resources.Route.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Placeholder Service %q should exist for a default Route: %v", resources.Route.Name, err)
	}
	if !metav1.IsControlledBy(svc, resources.Route) {
		t.Errorf("Placeholder Service is not owned by Route %q", resources.Route.Name)
	}
}

// TestRoutePlaceholderOptOut covers B1: a ksvc annotated with
// serving.knative.dev/route-placeholder=disabled must not get the headless
// placeholder Service, while Route.Status.Address stays populated and the
// Route.Status.URL (which comes from the domain template, not the placeholder)
// is unaffected.
func TestRoutePlaceholderOptOut(t *testing.T) {
	t.Parallel()

	clients := e2e.Setup(t)
	names := test.ResourceNames{
		Service: test.ObjectNameForTest(t),
		Image:   test.HelloWorld,
	}
	test.EnsureTearDown(t, clients, &names)

	resources, err := v1test.CreateServiceReady(t, clients, &names,
		rtesting.WithServiceAnnotations(map[string]string{
			serving.RoutePlaceholderAnnotationKey: serving.RoutePlaceholderDisabled,
		}))
	if err != nil {
		t.Fatalf("Failed to create Service: %v", err)
	}

	// The Route label is what the placeholder sweep selects on, so wait for the
	// reconciler to settle rather than racing the very first reconcile.
	placeholder := resources.Route.Name
	if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, pollTimeout, true,
		func(context.Context) (bool, error) {
			_, err := clients.KubeClient.CoreV1().Services(test.ServingFlags.TestNamespace).Get(
				context.Background(), placeholder, metav1.GetOptions{})
			return apierrs.IsNotFound(err), nil
		}); err != nil {
		t.Fatalf("Placeholder Service %q still exists after opting out: %v", placeholder, err)
	}

	// Status.URL comes from the domain template and must be untouched.
	if resources.Route.Status.URL == nil || resources.Route.Status.URL.Host == "" {
		t.Errorf("Route.Status.URL is empty, B1 must not affect it")
	}

	// Status.Address must still resolve to something. It is derived from the
	// ingress load balancer now, not from the (absent) placeholder Service.
	if resources.Route.Status.Address == nil || resources.Route.Status.Address.URL == nil {
		t.Fatalf("Route.Status.Address is empty although placeholder is disabled")
	}
	addrHost := resources.Route.Status.Address.URL.Host
	if strings.HasPrefix(addrHost, placeholder+".") {
		t.Errorf("Route.Status.Address still points at the deleted placeholder: %q", addrHost)
	}

	// And the service must still serve traffic.
	assertServes(t, clients, resources)
}

// TestServiceContraction covers B2 end to end: with the private Service gone,
// the revision must still start cold, scale to zero and start again.
//
// The assertions are deliberately layered:
//   - the private Service is absent (the switch did something),
//   - BOTH the legacy Endpoints and the EndpointSlice exist (consumers read
//     different shapes; a missing slice is invisible to unit tests),
//   - SKS.Status.PrivateServiceName is still set (the KPA readiness gate),
//   - traffic works across a scale-to-zero cycle.
func TestServiceContraction(t *testing.T) {
	t.Parallel()

	clients := e2e.Setup(t)
	names := test.ResourceNames{
		Service: test.ObjectNameForTest(t),
		Image:   test.HelloWorld,
	}
	test.EnsureTearDown(t, clients, &names)

	resources, err := v1test.CreateServiceReady(t, clients, &names,
		// The SKS annotation has to ride on the revision template: the PA is
		// built from the Revision and only inherits template annotations.
		rtesting.WithConfigAnnotations(map[string]string{
			networking.ServiceContractionAnnotationKey: networking.ServiceContractionEnabled,
		}))
	if err != nil {
		t.Fatalf("Failed to create Service: %v", err)
	}

	rev := resources.Revision.Name
	privateName := sksresourcenames.PrivateService(rev)

	t.Run("private service is gone", func(t *testing.T) {
		if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, pollTimeout, true,
			func(context.Context) (bool, error) {
				_, err := clients.KubeClient.CoreV1().Services(test.ServingFlags.TestNamespace).Get(
					context.Background(), privateName, metav1.GetOptions{})
				return apierrs.IsNotFound(err), nil
			}); err != nil {
			t.Fatalf("Private Service %q still exists: %v", privateName, err)
		}
	})

	t.Run("private endpoints exist", func(t *testing.T) {
		assertEndpointsPopulated(t, clients, privateName)
	})

	t.Run("private endpointslice exists", func(t *testing.T) {
		assertEndpointSlicePopulated(t, clients, privateName)
	})

	t.Run("kpa readiness gate untouched", func(t *testing.T) {
		if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, pollTimeout, true,
			func(context.Context) (bool, error) {
				sks, err := clients.NetworkingClient.ServerlessServices.Get(
					context.Background(), rev, metav1.GetOptions{})
				if err != nil {
					return false, nil //nolint:nilerr
				}
				// The KPA refuses to scale a revision whose SKS has no
				// PrivateServiceName; contraction keeps it set.
				return sks.Status.PrivateServiceName == privateName, nil
			}); err != nil {
			t.Fatalf("SKS.Status.PrivateServiceName never settled on %q: %v", privateName, err)
		}
	})

	t.Run("cold start serves", func(t *testing.T) {
		assertServes(t, clients, resources)
	})

	t.Run("scales to zero", func(t *testing.T) {
		deployment := revisionresourcenames.Deployment(resources.Revision)
		if err := e2e.WaitForScaleToZero(t, deployment, clients); err != nil {
			t.Fatalf("Revision did not scale to zero: %v", err)
		}
	})

	t.Run("cold start serves again", func(t *testing.T) {
		// Give the Endpoints/EndpointSlice a moment to reflect the scale-down
		// before driving traffic back through the activator.
		assertEndpointsDrained(t, clients, privateName)
		assertServes(t, clients, resources)
	})
}

// assertServes drives one request through the Route and requires a 200.
func assertServes(t *testing.T, clients *test.Clients, resources *v1test.ResourceObjects) {
	t.Helper()

	if resources.Route.Status.URL == nil {
		t.Fatal("Route.Status.URL is nil")
	}
	if _, err := pkgTest.CheckEndpointState(
		context.Background(),
		clients.KubeClient,
		t.Logf,
		resources.Route.Status.URL.URL(),
		spoof.IsStatusOK,
		"WaitForSuccessfulResponse",
		test.ServingFlags.ResolvableDomain,
		test.AddRootCAtoTransport(context.Background(), t.Logf, clients, test.ServingFlags.HTTPS),
	); err != nil {
		t.Fatalf("Expected 200 from %s: %v", resources.Route.Status.URL.URL(), err)
	}
}

// assertEndpointsPopulated waits until the legacy Endpoints object carries at
// least one address on the backend HTTP port.
func assertEndpointsPopulated(t *testing.T, clients *test.Clients, name string) {
	t.Helper()

	if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, pollTimeout, true,
		func(context.Context) (bool, error) {
			eps, err := clients.KubeClient.CoreV1().Endpoints(test.ServingFlags.TestNamespace).Get(
				context.Background(), name, metav1.GetOptions{})
			if err != nil {
				return false, nil //nolint:nilerr
			}
			return len(readyEndpointAddresses(eps)) > 0, nil
		}); err != nil {
		t.Fatalf("Endpoints %q never got ready addresses: %v", name, err)
	}
}

// assertEndpointsDrained waits until no ready address is left, i.e. the
// revision really scaled down rather than merely reporting zero replicas.
func assertEndpointsDrained(t *testing.T, clients *test.Clients, name string) {
	t.Helper()

	if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, pollTimeout, true,
		func(context.Context) (bool, error) {
			slices, err := test.EndpointSlicesForService(clients.KubeClient, test.ServingFlags.TestNamespace, name)
			if err != nil {
				return false, nil //nolint:nilerr
			}
			return test.ReadyAddressCount(slices) == 0, nil
		}); err != nil {
		t.Fatalf("EndpointSlice for %q never drained: %v", name, err)
	}
}

// assertEndpointSlicePopulated is the assertion that a unit test cannot make:
// kube-proxy reads EndpointSlices, so a contraction implementation that only
// writes legacy Endpoints looks fine in unit tests and breaks in a cluster.
func assertEndpointSlicePopulated(t *testing.T, clients *test.Clients, name string) {
	t.Helper()

	if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, pollTimeout, true,
		func(context.Context) (bool, error) {
			slices, err := test.EndpointSlicesForService(clients.KubeClient, test.ServingFlags.TestNamespace, name)
			if err != nil {
				return false, nil //nolint:nilerr
			}
			if test.ReadyAddressCount(slices) == 0 {
				return false, nil
			}
			// The slice has to advertise the backend port the activator and
			// the queue-proxy metrics scraper look for.
			return sliceHasPort(slices, int32(networking.BackendHTTPPort)), nil
		}); err != nil {
		t.Fatalf("EndpointSlice for %q never got ready addresses on port %d: %v",
			name, networking.BackendHTTPPort, err)
	}
}

func readyEndpointAddresses(eps *corev1.Endpoints) []string {
	var out []string
	for _, subset := range eps.Subsets {
		for _, addr := range subset.Addresses {
			if addr.IP != "" {
				out = append(out, addr.IP)
			}
		}
	}
	return out
}

func sliceHasPort(slices []discoveryv1.EndpointSlice, port int32) bool {
	for _, slice := range slices {
		for _, p := range slice.Ports {
			if p.Port != nil && *p.Port == port {
				return true
			}
		}
	}
	return false
}
