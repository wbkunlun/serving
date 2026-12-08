/*
Copyright 2019 The Knative Authors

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

package resources

import (
	"sort"

	pkgnet "knative.dev/networking/pkg/apis/networking"
	"knative.dev/networking/pkg/apis/networking/v1alpha1"
	"knative.dev/pkg/kmeta"
	"knative.dev/serving/pkg/apis/serving"
	servingv1 "knative.dev/serving/pkg/apis/serving/v1"
	"knative.dev/serving/pkg/networking"
	"knative.dev/serving/pkg/reconciler/serverlessservice/resources/names"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

// targetPort chooses the target (pod) port for the public and private service.
func targetPort(sks *v1alpha1.ServerlessService) intstr.IntOrString {
	if sks.Spec.ProtocolType == pkgnet.ProtocolH2C {
		return intstr.FromInt(networking.BackendHTTP2Port)
	}
	return intstr.FromInt(networking.BackendHTTPPort)
}

// MakePublicService constructs a K8s Service that is not backed a selector
// and will be manually reconciled by the SKS controller.
func MakePublicService(sks *v1alpha1.ServerlessService) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sks.Name,
			Namespace: sks.Namespace,
			Labels: kmeta.UnionMaps(sks.GetLabels(), map[string]string{
				// Add our own special key.
				networking.SKSLabelKey:    sks.Name,
				networking.ServiceTypeKey: string(networking.ServiceTypePublic),
			}),
			Annotations:     kmeta.CopyMap(sks.GetAnnotations()),
			OwnerReferences: []metav1.OwnerReference{*kmeta.NewControllerRef(sks)},
		},
		Spec: corev1.ServiceSpec{
			Ports: makePublicServicePorts(sks),
		},
	}
}

func makePublicServicePorts(sks *v1alpha1.ServerlessService) []corev1.ServicePort {
	ports := []corev1.ServicePort{{
		Name:        pkgnet.ServicePortName(sks.Spec.ProtocolType),
		Protocol:    corev1.ProtocolTCP,
		AppProtocol: pkgnet.AppProtocol(sks.Spec.ProtocolType),
		//nolint:gosec //ignore integer overflow since pkgnet is bounded
		Port:       int32(pkgnet.ServicePort(sks.Spec.ProtocolType)),
		TargetPort: targetPort(sks),
	}, {
		// The HTTPS port is used when activator-ca is enabled.
		// Although it is not used by default, we put it here as it should be harmless
		// and makes the code simple.
		Name:       pkgnet.ServicePortNameHTTPS,
		Protocol:   corev1.ProtocolTCP,
		Port:       pkgnet.ServiceHTTPSPort,
		TargetPort: intstr.FromInt(networking.BackendHTTPSPort),
	}}
	return ports
}

// MakePublicEndpoints constructs a K8s Endpoints that is not backed a selector
// and will be manually reconciled by the SKS controller.
func MakePublicEndpoints(sks *v1alpha1.ServerlessService, src *corev1.Endpoints) *corev1.Endpoints {
	return &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sks.Name, // Name of Endpoints must match that of Service.
			Namespace: sks.Namespace,
			Labels: kmeta.UnionMaps(sks.GetLabels(), map[string]string{
				// Add our own special key.
				networking.SKSLabelKey:    sks.Name,
				networking.ServiceTypeKey: string(networking.ServiceTypePublic),
			}),
			Annotations:     kmeta.CopyMap(sks.GetAnnotations()),
			OwnerReferences: []metav1.OwnerReference{*kmeta.NewControllerRef(sks)},
		},
		Subsets: FilterSubsetPorts(sks, src.Subsets),
	}
}

// FilterSubsetPorts makes a copy of the ep.Subsets, filtering out ports
// that are not serving (e.g. 8012 for HTTP).
func FilterSubsetPorts(sks *v1alpha1.ServerlessService, subsets []corev1.EndpointSubset) []corev1.EndpointSubset {
	targetPort := targetPort(sks).IntVal
	return filterSubsetPorts(targetPort, subsets)
}

// filterSubsetPorts internal implementation that takes in port.
// Those are not arbitrary endpoints, but the endpoints we construct ourselves,
// thus we know that at least one of the ports will always match.
func filterSubsetPorts(targetPort int32, subsets []corev1.EndpointSubset) []corev1.EndpointSubset {
	if len(subsets) == 0 {
		return nil
	}
	ret := make([]corev1.EndpointSubset, len(subsets))
	for i, sss := range subsets {
		sst := sss
		sst.Ports = nil
		// Find the port we care about and remove all others.
		for j, p := range sss.Ports {
			switch p.Port {
			case networking.BackendHTTPSPort:
				fallthrough
			case targetPort:
				sst.Ports = append(sst.Ports, sss.Ports[j])
			}
		}
		ret[i] = sst
	}
	return ret
}

// MakePrivateService constructs a K8s service, that is backed by the pod selector
// matching pods created by the revision.
func MakePrivateService(sks *v1alpha1.ServerlessService, selector map[string]string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      names.PrivateService(sks.Name),
			Namespace: sks.Namespace,
			Labels: kmeta.UnionMaps(sks.GetLabels(), map[string]string{
				// Add our own special key.
				networking.SKSLabelKey:    sks.Name,
				networking.ServiceTypeKey: string(networking.ServiceTypePrivate),
			}),
			Annotations:     kmeta.CopyMap(sks.GetAnnotations()),
			OwnerReferences: []metav1.OwnerReference{*kmeta.NewControllerRef(sks)},
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{
				Name:        pkgnet.ServicePortName(sks.Spec.ProtocolType),
				Protocol:    corev1.ProtocolTCP,
				AppProtocol: pkgnet.AppProtocol(sks.Spec.ProtocolType),
				Port:        pkgnet.ServiceHTTPPort,
				// This one is matching the public one, since this is the
				// port queue-proxy listens on.
				TargetPort: targetPort(sks),
			}, {
				Name:       pkgnet.ServicePortNameHTTPS,
				Protocol:   corev1.ProtocolTCP,
				Port:       pkgnet.ServiceHTTPSPort,
				TargetPort: intstr.FromInt(networking.BackendHTTPSPort),
			}, {
				Name:       servingv1.AutoscalingQueueMetricsPortName,
				Protocol:   corev1.ProtocolTCP,
				Port:       networking.AutoscalingQueueMetricsPort,
				TargetPort: intstr.FromString(servingv1.AutoscalingQueueMetricsPortName),
			}, {
				Name:       servingv1.UserQueueMetricsPortName,
				Protocol:   corev1.ProtocolTCP,
				Port:       networking.UserQueueMetricsPort,
				TargetPort: intstr.FromString(servingv1.UserQueueMetricsPortName),
			}, {
				// When run with the Istio mesh and with the pod-addressability feature
				// enabled, this mirrors the target port to the "outer" service port to
				// instruct Istio to open the respective listener on the pod.
				Name:       pkgnet.ServicePortName(sks.Spec.ProtocolType) + "-istio",
				Protocol:   corev1.ProtocolTCP,
				Port:       targetPort(sks).IntVal,
				TargetPort: targetPort(sks),
			}},
			Selector: selector,
		},
	}
}

// MakePrivateEndpoints constructs the Endpoints object that carries the revision
// pod addresses for an SKS, without a matching K8s Service.
//
// Upstream knative pairs this Endpoints with a selector-backed private Service
// whose only job is to let the endpoints controller populate the subsets. When
// ServiceContraction is enabled we skip the Service entirely and populate the
// subsets here instead: the consumers (activator's revision backend watcher and
// the KPA metrics scraper) only ever read this Endpoints object, never the
// Service.
//
// addressByPodIP maps pod name to pod IP. Pods without an IP (not scheduled yet)
// are skipped. Ports mirror MakePrivateService so consumers resolve the same
// names/ports they always did.
func MakePrivateEndpoints(sks *v1alpha1.ServerlessService, addressByPodIP map[string]string) *corev1.Endpoints {
	// Sort for a stable output so we do not churn the object on every reconcile.
	podNames := make([]string, 0, len(addressByPodIP))
	for name := range addressByPodIP {
		podNames = append(podNames, name)
	}
	sort.Strings(podNames)

	var addresses []corev1.EndpointAddress
	for _, name := range podNames {
		ip := addressByPodIP[name]
		if ip == "" {
			continue
		}
		addresses = append(addresses, corev1.EndpointAddress{IP: ip})
	}

	// The API server rejects a subset with neither addresses nor
	// notReadyAddresses, so the scaled-to-zero state has to be expressed as
	// "no subsets" — the same shape the endpoints controller produces when a
	// Service has no ready backends.
	var subsets []corev1.EndpointSubset
	if len(addresses) > 0 {
		subsets = []corev1.EndpointSubset{{
			Addresses: addresses,
			Ports:     privateEndpointPorts(sks),
		}}
	}

	return &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{
			Name:      names.PrivateService(sks.Name),
			Namespace: sks.Namespace,
			Labels: kmeta.UnionMaps(sks.GetLabels(), map[string]string{
				networking.SKSLabelKey:    sks.Name,
				networking.ServiceTypeKey: string(networking.ServiceTypePrivate),
				// The activator's revision-backend watcher maps an Endpoints update
				// back to a revision through this label; the endpoints controller used
				// to copy it from the Service selector, so we have to set it here.
				// The SKS carries it because labels are copied PA->SKS and PA->Revision.
				serving.RevisionLabelKey: sks.Labels[serving.RevisionLabelKey],
			}),
			Annotations:     kmeta.CopyMap(sks.GetAnnotations()),
			OwnerReferences: []metav1.OwnerReference{*kmeta.NewControllerRef(sks)},
		},
		Subsets: subsets,
	}
}

// privateEndpointPorts mirrors the port set of MakePrivateService.
func privateEndpointPorts(sks *v1alpha1.ServerlessService) []corev1.EndpointPort {
	return []corev1.EndpointPort{{
		Name:     pkgnet.ServicePortName(sks.Spec.ProtocolType),
		Protocol: corev1.ProtocolTCP,
		Port:     networking.BackendHTTPPort,
	}, {
		Name:     pkgnet.ServicePortNameHTTPS,
		Protocol: corev1.ProtocolTCP,
		Port:     networking.BackendHTTPSPort,
	}, {
		Name:     servingv1.AutoscalingQueueMetricsPortName,
		Protocol: corev1.ProtocolTCP,
		Port:     networking.AutoscalingQueueMetricsPort,
	}, {
		Name:     servingv1.UserQueueMetricsPortName,
		Protocol: corev1.ProtocolTCP,
		Port:     networking.UserQueueMetricsPort,
	}}
}

// MakePrivateEndpointSlice constructs the EndpointSlice that mirrors a
// contracted SKS' private Endpoints.
//
// The endpoints controller normally derives EndpointSlices from the private
// Service's selector. With the Service gone we have to publish both shapes:
// kube-proxy and knative's own test helpers read EndpointSlices, while the
// activator's revision watcher and the KPA readiness check read the legacy
// Endpoints object.
//
// addressByPodIP maps pod name to pod IP; entries without an IP are skipped.
// The slice name must be deterministic so repeated reconciles update the same
// object instead of accumulating slices.
func MakePrivateEndpointSlice(sks *v1alpha1.ServerlessService, addressByPodIP map[string]string) *discoveryv1.EndpointSlice {
	ready := true

	podNames := make([]string, 0, len(addressByPodIP))
	for name := range addressByPodIP {
		podNames = append(podNames, name)
	}
	sort.Strings(podNames)

	var endpoints []discoveryv1.Endpoint
	for _, name := range podNames {
		ip := addressByPodIP[name]
		if ip == "" {
			continue
		}
		endpoints = append(endpoints, discoveryv1.Endpoint{
			Addresses:  []string{ip},
			Conditions: discoveryv1.EndpointConditions{Ready: &ready},
			TargetRef: &corev1.ObjectReference{
				Kind:      "Pod",
				Name:      name,
				Namespace: sks.Namespace,
			},
		})
	}

	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      names.PrivateService(sks.Name),
			Namespace: sks.Namespace,
			Labels: kmeta.UnionMaps(sks.GetLabels(), map[string]string{
				networking.SKSLabelKey:    sks.Name,
				networking.ServiceTypeKey: string(networking.ServiceTypePrivate),
				serving.RevisionLabelKey:  sks.Labels[serving.RevisionLabelKey],
				// Required by kube-proxy / consumers to associate the slice with
				// the (service-less) name it belongs to.
				discoveryv1.LabelServiceName: names.PrivateService(sks.Name),
				discoveryv1.LabelManagedBy:   "wefunction-sks-controller",
			}),
			Annotations:     kmeta.CopyMap(sks.GetAnnotations()),
			OwnerReferences: []metav1.OwnerReference{*kmeta.NewControllerRef(sks)},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   endpoints,
		Ports: []discoveryv1.EndpointPort{{
			Name:     ptr.To(pkgnet.ServicePortName(sks.Spec.ProtocolType)),
			Protocol: ptr.To(corev1.ProtocolTCP),
			Port:     ptr.To(int32(networking.BackendHTTPPort)),
		}, {
			Name:     ptr.To(pkgnet.ServicePortNameHTTPS),
			Protocol: ptr.To(corev1.ProtocolTCP),
			Port:     ptr.To(int32(networking.BackendHTTPSPort)),
		}, {
			Name:     ptr.To(servingv1.AutoscalingQueueMetricsPortName),
			Protocol: ptr.To(corev1.ProtocolTCP),
			Port:     ptr.To(int32(networking.AutoscalingQueueMetricsPort)),
		}, {
			Name:     ptr.To(servingv1.UserQueueMetricsPortName),
			Protocol: ptr.To(corev1.ProtocolTCP),
			Port:     ptr.To(int32(networking.UserQueueMetricsPort)),
		}},
	}
}
