package resources

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestBuildResourcesMemoryLimit(t *testing.T) {
	for _, tc := range []struct {
		name, request, limit, wantRequest, wantLimit string
	}{
		{"defaults", "", "", "128Mi", "512Mi"},
		{"above request", "128Mi", "256Mi", "128Mi", "256Mi"},
		{"equal", "256Mi", "256Mi", "256Mi", "256Mi"},
		{"clamped binary", "1Gi", "512Mi", "1Gi", "1Gi"},
		{"clamped decimal", "1500M", "1G", "1500M", "1500M"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqs := buildResources(DeploymentOpts{MemoryRequest: tc.request, MemoryLimit: tc.limit})
			request := reqs.Requests[corev1.ResourceMemory]
			limit := reqs.Limits[corev1.ResourceMemory]
			wantRequest := resource.MustParse(tc.wantRequest)
			wantLimit := resource.MustParse(tc.wantLimit)
			if request.Cmp(wantRequest) != 0 || limit.Cmp(wantLimit) != 0 {
				t.Fatalf("memory request/limit = %s/%s, want %s/%s", request.String(), limit.String(), wantRequest.String(), wantLimit.String())
			}
			limit.Add(resource.MustParse("1"))
			reqs.Limits[corev1.ResourceMemory] = limit
			unchanged := reqs.Requests[corev1.ResourceMemory]
			if unchanged.Cmp(wantRequest) != 0 {
				t.Fatal("updating the limit changed the request")
			}
		})
	}
}
