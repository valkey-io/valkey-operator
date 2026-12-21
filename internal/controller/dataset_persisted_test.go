/*
Copyright 2026 Valkey Contributors.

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

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	valkeyiov1alpha1 "github.com/valkey-io/valkey-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func datasetPersistedScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, valkeyiov1alpha1.AddToScheme(scheme))
	return scheme
}

func withDatasetPersisted(node *valkeyiov1alpha1.ValkeyNode, status metav1.ConditionStatus) {
	if status == "" {
		return
	}
	meta.SetStatusCondition(&node.Status.Conditions, metav1.Condition{
		Type: valkeyiov1alpha1.ValkeyNodeConditionDatasetPersisted, Status: status, Reason: "Test",
	})
}

func TestDatasetPersistedStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config map[string]string
		want   metav1.ConditionStatus
	}{
		{"RDB and AOF off", map[string]string{"save": "", "appendonly": "no", "dir": "/data"}, metav1.ConditionFalse},
		{"RDB snapshots on", map[string]string{"save": "3600 1 300 100", "appendonly": "no", "dir": "/data"}, metav1.ConditionTrue},
		{"AOF on", map[string]string{"save": "", "appendonly": "yes", "dir": "/data"}, metav1.ConditionTrue},
		{"dir below the data volume", map[string]string{"save": "3600 1", "appendonly": "no", "dir": "/data/valkey"}, metav1.ConditionTrue},
		{"dir outside the data volume", map[string]string{"save": "3600 1", "appendonly": "yes", "dir": "/tmp"}, metav1.ConditionFalse},
		{"dir sharing the data volume's prefix", map[string]string{"save": "3600 1", "appendonly": "no", "dir": "/database"}, metav1.ConditionFalse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, reason, message := datasetPersistedStatus(tc.config)
			assert.Equal(t, tc.want, status)
			if tc.want == metav1.ConditionTrue {
				assert.Equal(t, valkeyiov1alpha1.ValkeyNodeReasonPersistenceEnabled, reason)
			} else {
				assert.Equal(t, valkeyiov1alpha1.ValkeyNodeReasonPersistenceDisabled, reason)
			}
			assert.Contains(t, message, tc.config["dir"])
		})
	}
}

func TestMeasureDatasetPersisted(t *testing.T) {
	persistent := func() *valkeyiov1alpha1.ValkeyNode {
		node := newTestValkeyNode("c-0-0", "ns")
		node.Spec.Persistence = &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("1Gi")}
		return node
	}

	t.Run("without persistence it is False without asking the server", func(t *testing.T) {
		r := &ValkeyNodeReconciler{persistenceConfigFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) (map[string]string, error) {
			t.Error("unexpected CONFIG GET")
			return nil, nil
		}}
		cond := r.measureDatasetPersisted(context.Background(), newTestValkeyNode("c-0-0", "ns"))
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, valkeyiov1alpha1.ValkeyNodeReasonNoPersistentVolume, cond.Reason)
	})

	t.Run("maps the server's values", func(t *testing.T) {
		r := &ValkeyNodeReconciler{persistenceConfigFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) (map[string]string, error) {
			return map[string]string{"save": "", "appendonly": "yes", "dir": "/data"}, nil
		}}
		cond := r.measureDatasetPersisted(context.Background(), persistent())
		require.NotNil(t, cond)
		assert.Equal(t, valkeyiov1alpha1.ValkeyNodeConditionDatasetPersisted, cond.Type)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
	})

	for _, tc := range []struct {
		name      string
		err       error
		transient bool
	}{
		{"connection refused", fmt.Errorf("dial: %w", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}), true},
		{"connection closed", io.EOF, true},
		{"connection closed mid-reply", fmt.Errorf("read: %w", io.ErrUnexpectedEOF), true},
		{"read deadline", &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, true},
		{"context deadline", context.DeadlineExceeded, true},
		{"network timeout", &net.DNSError{Err: "i/o timeout", IsTimeout: true}, true},
		{"unknown command", errors.New("ERR unknown command 'CONFIG'"), false},
		{"no permission", errors.New("NOPERM User operator has no permissions to run the 'config|get' command"), false},
		{"wrong password", errors.New("WRONGPASS invalid username-password pair or user is disabled."), false},
		{"TLS failure", errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority"), false},
		{"busy script", errors.New("BUSY Valkey is busy running a script."), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &ValkeyNodeReconciler{persistenceConfigFunc: func(context.Context, *valkeyiov1alpha1.ValkeyNode) (map[string]string, error) {
				return nil, tc.err
			}}
			cond := r.measureDatasetPersisted(context.Background(), persistent())
			if tc.transient {
				assert.Nil(t, cond, "a transient failure leaves the condition as it is")
				return
			}
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionUnknown, cond.Status)
			assert.Equal(t, valkeyiov1alpha1.ValkeyNodeReasonMeasurementFailed, cond.Reason)
		})
	}
}

// datasetPersistedStatusFixture is a persistent StatefulSet node whose pod is
// ready. rolledOut puts the pod on the StatefulSet's update revision.
func datasetPersistedStatusFixture(t *testing.T, existing metav1.ConditionStatus, rolledOut bool,
	config func(context.Context, *valkeyiov1alpha1.ValkeyNode) (map[string]string, error)) (*ValkeyNodeReconciler, *valkeyiov1alpha1.ValkeyNode) {
	t.Helper()
	node := newTestValkeyNode("c-0-0", "ns")
	node.Labels = map[string]string{LabelCluster: "c"}
	node.Spec.WorkloadType = valkeyiov1alpha1.WorkloadTypeStatefulSet
	node.Spec.Persistence = &valkeyiov1alpha1.PersistenceSpec{Size: resource.MustParse("1Gi")}
	withDatasetPersisted(node, existing)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(node), Namespace: node.Namespace, Generation: 1},
		Spec:       appsv1.StatefulSetSpec{Replicas: new(int32(1))},
		Status:     appsv1.StatefulSetStatus{ObservedGeneration: 1, UpdatedReplicas: 1, UpdateRevision: "rev-new"},
	}
	podLabels := valkeyNodeLabels(node)
	podLabels[appsv1.StatefulSetRevisionLabel] = "rev-old"
	if rolledOut {
		podLabels[appsv1.StatefulSetRevisionLabel] = "rev-new"
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: valkeyNodeResourceName(node) + "-0", Namespace: node.Namespace, Labels: podLabels},
		Status: corev1.PodStatus{
			PodIP:      "10.0.0.1",
			Conditions: []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}},
		},
	}
	scheme := datasetPersistedScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, sts, pod).
		WithStatusSubresource(&valkeyiov1alpha1.ValkeyNode{}).Build()
	r := &ValkeyNodeReconciler{
		Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(8),
		resolveRoleFunc:       func(context.Context, *valkeyiov1alpha1.ValkeyNode) string { return RolePrimary },
		persistenceConfigFunc: config,
	}
	return r, node
}

func TestUpdateStatusMeasuresDatasetPersisted(t *testing.T) {
	persisting := func(_ context.Context, node *valkeyiov1alpha1.ValkeyNode) (map[string]string, error) {
		if node.Status.PodIP != "10.0.0.1" {
			return nil, fmt.Errorf("dialed %q, not the rolled-out pod", node.Status.PodIP)
		}
		return map[string]string{"save": "3600 1", "appendonly": "no", "dir": "/data"}, nil
	}
	notPersisting := func(context.Context, *valkeyiov1alpha1.ValkeyNode) (map[string]string, error) {
		return map[string]string{"save": "", "appendonly": "no", "dir": "/data"}, nil
	}
	refused := func(context.Context, *valkeyiov1alpha1.ValkeyNode) (map[string]string, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	}
	noPerm := func(context.Context, *valkeyiov1alpha1.ValkeyNode) (map[string]string, error) {
		return nil, errors.New("NOPERM no permissions to run the 'config|get' command")
	}

	for _, tc := range []struct {
		name      string
		existing  metav1.ConditionStatus
		rolledOut bool
		config    func(context.Context, *valkeyiov1alpha1.ValkeyNode) (map[string]string, error)
		// want is DatasetPersisted after the pass; "" means absent.
		want      metav1.ConditionStatus
		wantReady bool
	}{
		{name: "measures True on the rolled-out pod", rolledOut: true, config: persisting,
			want: metav1.ConditionTrue, wantReady: true},
		{name: "replaces a measured value", existing: metav1.ConditionTrue, rolledOut: true, config: notPersisting,
			want: metav1.ConditionFalse, wantReady: true},
		{name: "a transient failure leaves a measured value", existing: metav1.ConditionFalse, rolledOut: true, config: refused,
			want: metav1.ConditionFalse, wantReady: true},
		{name: "a transient failure without a value holds Ready", rolledOut: true, config: refused},
		{name: "a refused measurement without a value is Unknown and does not hold Ready", rolledOut: true, config: noPerm,
			want: metav1.ConditionUnknown, wantReady: true},
		{name: "a refused measurement leaves a measured value", existing: metav1.ConditionTrue, rolledOut: true, config: noPerm,
			want: metav1.ConditionTrue, wantReady: true},
		{name: "a pod not on the current template is not measured", existing: "", config: func(context.Context, *valkeyiov1alpha1.ValkeyNode) (map[string]string, error) {
			t.Error("unexpected CONFIG GET on a pod not rolled out")
			return nil, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, node := datasetPersistedStatusFixture(t, tc.existing, tc.rolledOut, tc.config)
			_, err := r.updateStatus(ctx, node, nil)
			require.NoError(t, err)

			stored := &valkeyiov1alpha1.ValkeyNode{}
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(node), stored))
			cond := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionDatasetPersisted)
			if tc.want == "" {
				assert.Nil(t, cond)
			} else if assert.NotNil(t, cond) {
				assert.Equal(t, tc.want, cond.Status)
			}
			assert.Equal(t, tc.wantReady, nodeReady(stored))
			if tc.rolledOut && tc.want == "" {
				ready := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionReady)
				require.NotNil(t, ready)
				assert.Equal(t, valkeyiov1alpha1.ValkeyNodeReasonPodNotReady, ready.Reason)
				assert.Contains(t, ready.Message, "persists its dataset")
			}
		})
	}
}

func TestEnsureStatefulSetForgetsDatasetPersistedOnlyWhenTheTemplateRolls(t *testing.T) {
	for _, tc := range []struct {
		name              string
		missing           bool
		serviceNameChange bool
		templateChanged   bool
		wantKept          bool
	}{
		{name: "unchanged template keeps the condition", wantKept: true},
		{name: "rolled template removes the condition", templateChanged: true},
		{name: "serviceName recreate on the same template keeps the condition", serviceNameChange: true, wantKept: true},
		{name: "serviceName recreate with a rolled template removes the condition", serviceNameChange: true, templateChanged: true},
		{name: "creating the StatefulSet removes the condition", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := datasetPersistedScheme(t)
			node := newTestValkeyNode("c-0-0", "ns")
			node.UID = "node-uid"
			node.Labels = map[string]string{LabelCluster: "c"}
			node.Spec.ConfigRevision = "aaaaaaaaaaaa"
			node.OwnerReferences = testParentRefs()
			withDatasetPersisted(node, metav1.ConditionFalse)

			desired, err := buildValkeyNodeStatefulSet(node)
			require.NoError(t, err)
			desired.Spec.Template.Annotations = buildPodTemplateAnnotations(node)
			node.Spec.WorkloadRevision = podTemplateRollHash(desired.Spec.Template)

			objects := []client.Object{node}
			if !tc.missing {
				observed := desired.DeepCopy()
				if tc.serviceNameChange {
					observed.Spec.ServiceName = "valkey-c-0-0-old"
				}
				if tc.templateChanged {
					observed.Spec.Template.Annotations = map[string]string{"example.com/changed": "old"}
				}
				objects = append(objects, observed)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithStatusSubresource(&valkeyiov1alpha1.ValkeyNode{}).Build()
			r := &ValkeyNodeReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(16)}

			require.NoError(t, r.ensureStatefulSet(ctx, node))

			stored := &valkeyiov1alpha1.ValkeyNode{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(node), stored))
			kept := meta.FindStatusCondition(stored.Status.Conditions, valkeyiov1alpha1.ValkeyNodeConditionDatasetPersisted) != nil
			assert.Equal(t, tc.wantKept, kept)
		})
	}

	t.Run("a failed status write leaves the template as it was", func(t *testing.T) {
		ctx := context.Background()
		scheme := datasetPersistedScheme(t)
		node := newTestValkeyNode("c-0-0", "ns")
		node.Labels = map[string]string{LabelCluster: "c"}
		node.Spec.ConfigRevision = "aaaaaaaaaaaa"
		node.OwnerReferences = testParentRefs()
		withDatasetPersisted(node, metav1.ConditionFalse)
		desired, err := buildValkeyNodeStatefulSet(node)
		require.NoError(t, err)
		desired.Spec.Template.Annotations = buildPodTemplateAnnotations(node)
		node.Spec.WorkloadRevision = podTemplateRollHash(desired.Spec.Template)
		observed := desired.DeepCopy()
		observed.Spec.Template.Annotations = map[string]string{"example.com/changed": "old"}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, observed).
			WithStatusSubresource(&valkeyiov1alpha1.ValkeyNode{}).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
					return errors.New("status write refused")
				},
			}).Build()
		r := &ValkeyNodeReconciler{Client: c, APIReader: c, Scheme: scheme, Recorder: events.NewFakeRecorder(16)}

		require.Error(t, r.ensureStatefulSet(ctx, node))
		stored := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(observed), stored))
		assert.Equal(t, observed.Spec.Template.Annotations, stored.Spec.Template.Annotations)
	})
}

func TestNewTakeoverVerdict(t *testing.T) {
	const deadID = "dead"
	node := func(name, id string, persisted metav1.ConditionStatus) valkeyiov1alpha1.ValkeyNode {
		n := valkeyiov1alpha1.ValkeyNode{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{LabelCluster: "c"}},
			Status:     valkeyiov1alpha1.ValkeyNodeStatus{ClusterNodeID: id},
		}
		withDatasetPersisted(&n, persisted)
		return n
	}
	pvc := func(name string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "ns", Labels: map[string]string{LabelCluster: "c"},
		}}
	}
	ownPVC := func(name string) *corev1.PersistentVolumeClaim {
		return pvc(valkeyNodePVCName(&valkeyiov1alpha1.ValkeyNode{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	}
	retain, deleted := valkeyiov1alpha1.PersistenceReclaimPolicyRetain, valkeyiov1alpha1.PersistenceReclaimPolicyDelete

	for _, tc := range []struct {
		name        string
		persistence *valkeyiov1alpha1.PersistenceSpec
		nodes       []valkeyiov1alpha1.ValkeyNode
		pvcs        []client.Object
		listErr     error
		want        bool
	}{
		{name: "1: without persistence no approval is needed",
			nodes: []valkeyiov1alpha1.ValkeyNode{node("c-0-0", deadID, metav1.ConditionTrue)}},
		{name: "2: a recorded primary that does not persist needs no approval", persistence: &valkeyiov1alpha1.PersistenceSpec{},
			nodes: []valkeyiov1alpha1.ValkeyNode{node("c-0-0", deadID, metav1.ConditionFalse)}},
		{name: "2: a recorded primary that persists needs approval", persistence: &valkeyiov1alpha1.PersistenceSpec{},
			nodes: []valkeyiov1alpha1.ValkeyNode{node("c-0-0", deadID, metav1.ConditionTrue)}, want: true},
		{name: "2: a recorded primary with Unknown needs approval", persistence: &valkeyiov1alpha1.PersistenceSpec{},
			nodes: []valkeyiov1alpha1.ValkeyNode{node("c-0-0", deadID, metav1.ConditionUnknown)}, want: true},
		{name: "2: a recorded primary not measured needs approval", persistence: &valkeyiov1alpha1.PersistenceSpec{},
			nodes: []valkeyiov1alpha1.ValkeyNode{node("c-0-0", deadID, "")}, want: true},
		{name: "3: an unrecorded primary with reclaimPolicy Retain needs approval",
			persistence: &valkeyiov1alpha1.PersistenceSpec{ReclaimPolicy: &retain},
			nodes:       []valkeyiov1alpha1.ValkeyNode{node("c-0-1", "r1", metav1.ConditionFalse)},
			pvcs:        []client.Object{ownPVC("c-0-1")}, want: true},
		{name: "3: an unrecorded primary with the default reclaimPolicy needs approval",
			persistence: &valkeyiov1alpha1.PersistenceSpec{},
			nodes:       []valkeyiov1alpha1.ValkeyNode{node("c-0-1", "r1", metav1.ConditionFalse)}, want: true},
		{name: "3: an unrecorded primary with reclaimPolicy Delete and nothing left needs no approval",
			persistence: &valkeyiov1alpha1.PersistenceSpec{ReclaimPolicy: &deleted},
			nodes:       []valkeyiov1alpha1.ValkeyNode{node("c-0-1", "r1", metav1.ConditionFalse), node("c-0-0", "", metav1.ConditionFalse)},
			pvcs:        []client.Object{ownPVC("c-0-1"), ownPVC("c-0-0")}},
		{name: "3: a ValkeyNode without an ID that may persist needs approval",
			persistence: &valkeyiov1alpha1.PersistenceSpec{ReclaimPolicy: &deleted},
			nodes:       []valkeyiov1alpha1.ValkeyNode{node("c-0-1", "r1", metav1.ConditionFalse), node("c-0-0", "", "")}, want: true},
		{name: "3: a PVC no ValkeyNode owns needs approval",
			persistence: &valkeyiov1alpha1.PersistenceSpec{ReclaimPolicy: &deleted},
			nodes:       []valkeyiov1alpha1.ValkeyNode{node("c-0-1", "r1", metav1.ConditionFalse)},
			pvcs:        []client.Object{ownPVC("c-0-1"), ownPVC("c-0-0")}, want: true},
		{name: "3: a failed PVC list needs approval",
			persistence: &valkeyiov1alpha1.PersistenceSpec{ReclaimPolicy: &deleted},
			nodes:       []valkeyiov1alpha1.ValkeyNode{node("c-0-1", "r1", metav1.ConditionFalse)},
			listErr:     errors.New("list refused"), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
			cluster.Spec.Persistence = tc.persistence
			c := fake.NewClientBuilder().WithScheme(datasetPersistedScheme(t)).WithObjects(tc.pvcs...).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if tc.listErr != nil {
							return tc.listErr
						}
						return c.List(ctx, list, opts...)
					},
				}).Build()
			r := &ValkeyClusterReconciler{Client: c, APIReader: c}
			needsApproval := r.newTakeoverVerdict(context.Background(), cluster, &valkeyiov1alpha1.ValkeyNodeList{Items: tc.nodes})
			assert.Equal(t, tc.want, needsApproval(deadID))
		})
	}

	t.Run("lists PVCs once per pass and keeps each verdict", func(t *testing.T) {
		lists := 0
		deleted := valkeyiov1alpha1.PersistenceReclaimPolicyDelete
		c := fake.NewClientBuilder().WithScheme(datasetPersistedScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					lists++
					return c.List(ctx, list, opts...)
				},
			}).Build()
		cluster := &valkeyiov1alpha1.ValkeyCluster{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"}}
		cluster.Spec.Persistence = &valkeyiov1alpha1.PersistenceSpec{ReclaimPolicy: &deleted}
		nodes := &valkeyiov1alpha1.ValkeyNodeList{Items: []valkeyiov1alpha1.ValkeyNode{node("c-0-1", "r1", metav1.ConditionFalse)}}
		r := &ValkeyClusterReconciler{Client: c, APIReader: c}
		needsApproval := r.newTakeoverVerdict(context.Background(), cluster, nodes)

		assert.False(t, needsApproval("dead-1"))
		assert.False(t, needsApproval("dead-2"))
		// A later change to the list does not change this pass's verdict.
		withDatasetPersisted(&nodes.Items[0], metav1.ConditionTrue)
		nodes.Items[0].Status.ClusterNodeID = "dead-1"
		assert.False(t, needsApproval("dead-1"))
		assert.Equal(t, 1, lists)
	})
}
