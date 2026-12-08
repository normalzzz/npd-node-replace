package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	nodeIssueReportv1alpha1 "xingzhan-node-autoreplace/pkg/apis/nodeIssueReport/v1alpha1"
	awspkg "xingzhan-node-autoreplace/pkg/aws"
	nirfake "xingzhan-node-autoreplace/pkg/generated/clientset/versioned/fake"

	"github.com/aws/aws-sdk-go-v2/aws"
	log "github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestReplaceRequiresMatchingPolicy(t *testing.T) {
	tests := []struct {
		name       string
		group      string
		status     nodeIssueReportv1alpha1.NodeStatus
		allow      bool
		dryRun     bool
		snsErr     error
		wantReason string
		wantAction nodeIssueReportv1alpha1.Action
		wantPhase  nodeIssueReportv1alpha1.Phase
	}{
		{
			name: "unmatched NotReady", group: "other", allow: true,
			status: nodeIssueReportv1alpha1.NodeNotReadyStatus, wantReason: "no-matching-tolerance-config",
			wantAction: nodeIssueReportv1alpha1.None, wantPhase: nodeIssueReportv1alpha1.PhaseNone,
		},
		{
			name: "unmatched Unknown", group: "other", allow: true,
			status: nodeIssueReportv1alpha1.NodeUnknownStatus, wantReason: "no-matching-tolerance-config",
			wantAction: nodeIssueReportv1alpha1.None, wantPhase: nodeIssueReportv1alpha1.PhaseNone,
		},
		{
			name: "matched and disabled", group: "target", allow: false,
			status: nodeIssueReportv1alpha1.NodeNotReadyStatus, wantReason: "not-allowed",
			wantAction: nodeIssueReportv1alpha1.None, wantPhase: nodeIssueReportv1alpha1.PhaseNone,
		},
		{
			name: "matched and allowed", group: "target", allow: true,
			status:     nodeIssueReportv1alpha1.NodeUnknownStatus,
			wantAction: nodeIssueReportv1alpha1.Replace, wantPhase: nodeIssueReportv1alpha1.PhaseReplace,
		},
		{
			name: "matched dry run", group: "target", allow: true, dryRun: true,
			status: nodeIssueReportv1alpha1.NodeNotReadyStatus, wantReason: "dry-run-replace",
			wantAction: nodeIssueReportv1alpha1.None, wantPhase: nodeIssueReportv1alpha1.PhaseNone,
		},
		{
			name: "unmatched SNS failure", group: "other", allow: true, snsErr: errors.New("SNS unavailable"),
			status: nodeIssueReportv1alpha1.NodeUnknownStatus, wantReason: "no-matching-tolerance-config",
			wantAction: nodeIssueReportv1alpha1.Replace, wantPhase: nodeIssueReportv1alpha1.PhaseNone,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ready := corev1.ConditionFalse
			if tt.status == nodeIssueReportv1alpha1.NodeUnknownStatus {
				ready = corev1.ConditionUnknown
			}
			node := newTestNode("node-1", map[string]string{"group": tt.group}, []corev1.NodeCondition{readyCondition(ready)}, nil)
			nir := (&NodeController{}).constructNodeIssueReportForNode(node)
			nir.Spec.Action = nodeIssueReportv1alpha1.Replace
			client := nirfake.NewSimpleClientset(nir)
			awsOperator := &mockAwsOperator{snsErr: tt.snsErr}
			config := &nodeIssueReportv1alpha1.ToleranceConfig{}
			config.Spec.Configs = []nodeIssueReportv1alpha1.ToleranceConfigEntry{{
				NodeLabel: "group=target", AllowOperation: tt.allow, DryRun: tt.dryRun,
			}}
			ctrl := &NIRController{
				nodeIssueReportClient: client,
				nodeIssueReportLister: &fakeNodeIssueReportLister{nirs: []*nodeIssueReportv1alpha1.NodeIssueReport{nir}},
				nodelister:            &fakeNodeLister{nodes: []*corev1.Node{node}},
				toleranceConfigLister: &fakeToleranceConfigLister{configs: []*nodeIssueReportv1alpha1.ToleranceConfig{config}},
				awsOperator:           awsOperator,
				queue:                 workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
				logger:                *log.WithField("component", "test"),
			}
			defer ctrl.queue.ShutDown()
			key := nir.Namespace + "/" + nir.Name
			ctrl.queue.Add(key)
			ctrl.processNextItem()
			got, err := client.NodeissuereporterV1alpha1().NodeIssueReports(nir.Namespace).Get(context.Background(), nir.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got.Spec.NodeStatus != tt.status || got.Spec.Action != tt.wantAction || got.Spec.Phase != tt.wantPhase {
				t.Fatalf("unexpected report after dispatch: %+v", got.Spec)
			}
			calls := awsOperator.snsNotifyCalls
			if tt.wantReason == "" {
				if len(calls) != 0 {
					t.Fatalf("unexpected notification: %v", calls)
				}
			} else if len(calls) != 1 || calls[0].Reason != tt.wantReason || calls[0].NIR.Spec.NodeStatus != tt.status {
				t.Fatalf("expected %s notification for %s, got %v", tt.wantReason, tt.status, calls)
			}
			if tt.snsErr != nil && ctrl.queue.NumRequeues(key) == 0 {
				t.Fatal("expected a retry after SNS failure")
			}
		})
	}
}

func TestReplaceSkipsRecreatedNode(t *testing.T) {
	original := newTestNode("node-1", nil, nil, nil)
	original.UID = "original-uid"
	nir := (&NodeController{}).constructNodeIssueReportForNode(original)
	nir.Spec.Phase = nodeIssueReportv1alpha1.PhaseReplace
	replacement := original.DeepCopy()
	replacement.UID = "new-uid"

	// The informer still has the old Node, while the API already serves its replacement.
	replacement.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}
	readNode := false
	kube, err := kubernetes.NewForConfig(&rest.Config{
		Host: "https://kubernetes.test",
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.Path != "/api/v1/nodes/node-1" {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
			}
			readNode = true
			resp := httptest.NewRecorder()
			resp.Header().Set("Content-Type", "application/json")
			err := json.NewEncoder(resp).Encode(replacement)
			return resp.Result(), err
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	awsOperator := &mockAwsOperator{}
	controller := &NIRController{
		kubeclient:            *kube,
		nodelister:            &fakeNodeLister{nodes: []*corev1.Node{original}},
		nodeIssueReportLister: &fakeNodeIssueReportLister{nirs: []*nodeIssueReportv1alpha1.NodeIssueReport{nir}},
		awsOperator:           awsOperator,
		queue:                 workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
		logger:                *log.WithField("component", "test"),
	}
	defer controller.queue.ShutDown()
	controller.queue.Add(nir.Namespace + "/" + nir.Name)
	controller.processNextItem()
	if !readNode {
		t.Fatal("expected live Node lookup")
	}
	if len(awsOperator.detachCalls) != 0 {
		t.Fatalf("replacement Node was detached: %v", awsOperator.detachCalls)
	}
}

func TestGetToleranceConfigForNode(t *testing.T) {
	node := newTestNode("node-1", map[string]string{
		"eks.amazonaws.com/nodegroup": "ng-1",
	}, nil, nil)
	unmatchedNode := newTestNode("node-2", map[string]string{
		"eks.amazonaws.com/nodegroup": "ng-other",
	}, nil, nil)
	nodeLister := &fakeNodeLister{nodes: []*corev1.Node{node, unmatchedNode}}

	entry1 := nodeIssueReportv1alpha1.ToleranceConfigEntry{
		NodeLabel:  "eks.amazonaws.com/nodegroup=ng-1",
		BucketSize: 10,
		Action:     "reboot",
	}
	entry2 := nodeIssueReportv1alpha1.ToleranceConfigEntry{
		NodeLabel:  "eks.amazonaws.com/nodegroup=ng-2",
		BucketSize: 20,
		Action:     "replace",
	}
	malformedEntry := nodeIssueReportv1alpha1.ToleranceConfigEntry{
		NodeLabel:  "malformed-no-equals",
		BucketSize: 5,
		Action:     "reboot",
	}

	tests := []struct {
		name       string
		nodeName   string
		configs    []*nodeIssueReportv1alpha1.ToleranceConfig
		wantNil    bool
		wantAction string
	}{
		{
			name:     "node labels match a ToleranceConfigEntry returns the entry",
			nodeName: "node-1",
			configs: []*nodeIssueReportv1alpha1.ToleranceConfig{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "tc-1"},
					Spec: nodeIssueReportv1alpha1.ToleranceConfigSpec{
						Configs: []nodeIssueReportv1alpha1.ToleranceConfigEntry{entry1},
					},
				},
			},
			wantNil:    false,
			wantAction: "reboot",
		},
		{
			name:     "node labels do not match any entry returns nil",
			nodeName: "node-2",
			configs: []*nodeIssueReportv1alpha1.ToleranceConfig{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "tc-1"},
					Spec: nodeIssueReportv1alpha1.ToleranceConfigSpec{
						Configs: []nodeIssueReportv1alpha1.ToleranceConfigEntry{entry1},
					},
				},
			},
			wantNil: true,
		},
		{
			name:     "multiple entries - returns first match",
			nodeName: "node-1",
			configs: []*nodeIssueReportv1alpha1.ToleranceConfig{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "tc-1"},
					Spec: nodeIssueReportv1alpha1.ToleranceConfigSpec{
						Configs: []nodeIssueReportv1alpha1.ToleranceConfigEntry{entry1, entry2},
					},
				},
			},
			wantNil:    false,
			wantAction: "reboot",
		},
		{
			name:     "malformed NodeLabel is skipped",
			nodeName: "node-1",
			configs: []*nodeIssueReportv1alpha1.ToleranceConfig{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "tc-1"},
					Spec: nodeIssueReportv1alpha1.ToleranceConfigSpec{
						Configs: []nodeIssueReportv1alpha1.ToleranceConfigEntry{malformedEntry, entry1},
					},
				},
			},
			wantNil:    false,
			wantAction: "reboot",
		},
		{
			name:     "no ToleranceConfig resources returns nil",
			nodeName: "node-1",
			configs:  nil,
			wantNil:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &NIRController{
				toleranceConfigLister: &fakeToleranceConfigLister{configs: tt.configs},
				nodelister:            nodeLister,
				logger:                *log.WithField("component", "test"),
			}
			nodeobj, _ := nodeLister.Get(tt.nodeName)
			got, err := ctrl.getToleranceConfigForNode(nodeobj)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantNil {
				if got != nil {
					t.Errorf("expected nil, got %+v", got)
				}
			} else {
				if got == nil {
					t.Fatal("expected non-nil entry, got nil")
				}
				if got.Action != tt.wantAction {
					t.Errorf("Action = %s, want %s", got.Action, tt.wantAction)
				}
			}
		})
	}
}

func TestFindReadyReplacementNode(t *testing.T) {
	now := time.Now()
	oldNode := newTestNodeWithCreationTime("old-node", map[string]string{
		"eks.amazonaws.com/nodegroup": "ng-1",
	}, []corev1.NodeCondition{readyCondition(corev1.ConditionTrue)}, metav1.Time{Time: now.Add(-1 * time.Hour)})

	recentReadyNode := newTestNodeWithCreationTime("new-node", map[string]string{
		"eks.amazonaws.com/nodegroup": "ng-1",
	}, []corev1.NodeCondition{readyCondition(corev1.ConditionTrue)}, metav1.Time{Time: now.Add(-5 * time.Minute)})

	differentNodegroup := newTestNodeWithCreationTime("other-ng-node", map[string]string{
		"eks.amazonaws.com/nodegroup": "ng-2",
	}, []corev1.NodeCondition{readyCondition(corev1.ConditionTrue)}, metav1.Time{Time: now.Add(-5 * time.Minute)})

	notReadyNode := newTestNodeWithCreationTime("not-ready-node", map[string]string{
		"eks.amazonaws.com/nodegroup": "ng-1",
	}, []corev1.NodeCondition{readyCondition(corev1.ConditionFalse)}, metav1.Time{Time: now.Add(-5 * time.Minute)})

	tests := []struct {
		name     string
		nodes    []*corev1.Node
		oldNode  *corev1.Node
		wantName string
	}{
		{
			name:     "matching node (same nodegroup, recent, Ready) returns its name",
			nodes:    []*corev1.Node{oldNode, recentReadyNode},
			oldNode:  oldNode,
			wantName: "new-node",
		},
		{
			name:     "no matching nodes returns empty string",
			nodes:    []*corev1.Node{oldNode, notReadyNode},
			oldNode:  oldNode,
			wantName: "",
		},
		{
			name:     "node in different nodegroup is rejected",
			nodes:    []*corev1.Node{oldNode, differentNodegroup},
			oldNode:  oldNode,
			wantName: "",
		},
		{
			name:     "old node itself is skipped",
			nodes:    []*corev1.Node{oldNode},
			oldNode:  oldNode,
			wantName: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &NIRController{
				nodelister: &fakeNodeLister{nodes: tt.nodes},
				logger:     *log.WithField("component", "test"),
			}
			got := ctrl.findReadyReplacementNode(tt.oldNode)
			if got != tt.wantName {
				t.Errorf("findReadyReplacementNode() = %q, want %q", got, tt.wantName)
			}
		})
	}
}

func TestCountActiveActionsForEntry(t *testing.T) {
	node1 := newTestNode("node-1", map[string]string{
		"eks.amazonaws.com/nodegroup": "ng-1",
	}, nil, nil)
	node2 := newTestNode("node-2", map[string]string{
		"eks.amazonaws.com/nodegroup": "ng-1",
	}, nil, nil)
	node3 := newTestNode("node-3", map[string]string{
		"eks.amazonaws.com/nodegroup": "ng-2",
	}, nil, nil)

	entry := &nodeIssueReportv1alpha1.ToleranceConfigEntry{
		NodeLabel: "eks.amazonaws.com/nodegroup=ng-1",
	}

	tests := []struct {
		name  string
		nirs  []*nodeIssueReportv1alpha1.NodeIssueReport
		nodes []*corev1.Node
		want  int32
	}{
		{
			name: "counts only active-phase NIRs matching the label",
			nirs: []*nodeIssueReportv1alpha1.NodeIssueReport{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "nir-1", Namespace: "default"},
					Spec: nodeIssueReportv1alpha1.NodeIssueReportSpec{
						NodeName: "node-1",
						Phase:    nodeIssueReportv1alpha1.PhaseReboot,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "nir-2", Namespace: "default"},
					Spec: nodeIssueReportv1alpha1.NodeIssueReportSpec{
						NodeName: "node-2",
						Phase:    nodeIssueReportv1alpha1.PhaseReplace,
					},
				},
			},
			nodes: []*corev1.Node{node1, node2},
			want:  2,
		},
		{
			name: "returns 0 when all NIRs are PhaseNone",
			nirs: []*nodeIssueReportv1alpha1.NodeIssueReport{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "nir-1", Namespace: "default"},
					Spec: nodeIssueReportv1alpha1.NodeIssueReportSpec{
						NodeName: "node-1",
						Phase:    nodeIssueReportv1alpha1.PhaseNone,
					},
				},
			},
			nodes: []*corev1.Node{node1},
			want:  0,
		},
		{
			name: "returns 0 when active NIR nodes don't match label",
			nirs: []*nodeIssueReportv1alpha1.NodeIssueReport{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "nir-3", Namespace: "default"},
					Spec: nodeIssueReportv1alpha1.NodeIssueReportSpec{
						NodeName: "node-3",
						Phase:    nodeIssueReportv1alpha1.PhaseReboot,
					},
				},
			},
			nodes: []*corev1.Node{node3},
			want:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &NIRController{
				nodeIssueReportLister: &fakeNodeIssueReportLister{nirs: tt.nirs},
				nodelister:            &fakeNodeLister{nodes: tt.nodes},
				logger:                *log.WithField("component", "test"),
			}
			got := ctrl.countActiveActionsForEntry(entry)
			if got != tt.want {
				t.Errorf("countActiveActionsForEntry() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestNotifyRebootOncePersistsAndDeduplicates(t *testing.T) {
	actionTime := metav1.NewTime(time.Date(2026, time.September, 3, 8, 28, 52, 123456789, time.UTC))
	nir := &nodeIssueReportv1alpha1.NodeIssueReport{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "node-1",
			Namespace: "default",
		},
		Spec: nodeIssueReportv1alpha1.NodeIssueReportSpec{
			NodeName:       "node-1",
			Action:         nodeIssueReportv1alpha1.Reboot,
			Phase:          nodeIssueReportv1alpha1.PhaseReboot,
			LastActionTime: actionTime,
		},
	}

	nirClient := nirfake.NewSimpleClientset(nir.DeepCopy())
	awsOperator := &mockAwsOperator{}
	ctrl := &NIRController{
		nodeIssueReportClient: nirClient,
		awsOperator:           awsOperator,
		logger:                *log.WithField("component", "test"),
	}

	updated, attempted, err := ctrl.notifyRebootOnce(context.Background(), nir, rebootStartedNotificationAnnotation, "reboot-started")
	if err != nil {
		t.Fatalf("first notifyRebootOnce() error = %v", err)
	}
	if !attempted {
		t.Fatal("first notifyRebootOnce() did not attempt a notification")
	}
	if len(awsOperator.snsNotifyCalls) != 1 {
		t.Fatalf("SNS calls = %d, want 1", len(awsOperator.snsNotifyCalls))
	}
	if awsOperator.snsNotifyCalls[0].Reason != "reboot-started" {
		t.Fatalf("SNS reason = %q, want reboot-started", awsOperator.snsNotifyCalls[0].Reason)
	}

	actionID := rebootNotificationActionID(nir)
	wantState := notificationAnnotationValue(notificationSent, actionID)
	if got := updated.Annotations[rebootStartedNotificationAnnotation]; got != wantState {
		t.Fatalf("persisted notification state = %q, want %q", got, wantState)
	}

	// Deliberately retry with the original stale informer snapshot. The helper
	// must read the persisted annotation and suppress the duplicate.
	updated, attempted, err = ctrl.notifyRebootOnce(context.Background(), nir, rebootStartedNotificationAnnotation, "reboot-started")
	if err != nil {
		t.Fatalf("second notifyRebootOnce() error = %v", err)
	}
	if attempted {
		t.Fatal("second notifyRebootOnce() attempted a duplicate notification")
	}
	if len(awsOperator.snsNotifyCalls) != 1 {
		t.Fatalf("SNS calls after retry = %d, want 1", len(awsOperator.snsNotifyCalls))
	}
}

func TestRebootNotificationUsesSeparatePersistentStates(t *testing.T) {
	actionTime := metav1.NewTime(time.Date(2026, time.September, 3, 8, 28, 52, 0, time.UTC))
	nir := &nodeIssueReportv1alpha1.NodeIssueReport{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1", Namespace: "default"},
		Spec: nodeIssueReportv1alpha1.NodeIssueReportSpec{
			NodeName:       "node-1",
			Action:         nodeIssueReportv1alpha1.Reboot,
			Phase:          nodeIssueReportv1alpha1.PhaseRebooted,
			LastActionTime: actionTime,
		},
	}

	nirClient := nirfake.NewSimpleClientset(nir.DeepCopy())
	awsOperator := &mockAwsOperator{}
	ctrl := &NIRController{
		nodeIssueReportClient: nirClient,
		awsOperator:           awsOperator,
		logger:                *log.WithField("component", "test"),
	}

	updated, _, err := ctrl.notifyRebootOnce(context.Background(), nir, rebootStartedNotificationAnnotation, "reboot-started")
	if err != nil {
		t.Fatalf("started notification error = %v", err)
	}
	updated, _, err = ctrl.notifyRebootOnce(context.Background(), updated, rebootCompletedNotificationAnnotation, "reboot-completed")
	if err != nil {
		t.Fatalf("completed notification error = %v", err)
	}

	if len(awsOperator.snsNotifyCalls) != 2 {
		t.Fatalf("SNS calls = %d, want 2", len(awsOperator.snsNotifyCalls))
	}
	if awsOperator.snsNotifyCalls[0].Reason != "reboot-started" || awsOperator.snsNotifyCalls[1].Reason != "reboot-completed" {
		t.Fatalf("SNS reasons = %q, %q", awsOperator.snsNotifyCalls[0].Reason, awsOperator.snsNotifyCalls[1].Reason)
	}
	if updated.Annotations[rebootStartedNotificationAnnotation] == "" {
		t.Fatal("reboot-started state was not persisted")
	}
	if updated.Annotations[rebootCompletedNotificationAnnotation] == "" {
		t.Fatal("reboot-completed state was not persisted")
	}
}

func TestIsDryRun(t *testing.T) {
	// For isDryRun, SNSNotify needs a real SNS client, so this test only checks the
	// boolean return value. When DryRun=true, isDryRun
	// returns true regardless of SNS notification success/failure.
	// We set SNS_TOPIC_ARN to avoid empty topic issues and create a real AwsOperator
	// with a dummy config so snscli is not nil (it will fail on Publish but isDryRun
	// catches the error).
	os.Setenv("SNS_TOPIC_ARN", "arn:aws:sns:us-east-1:123456789:test-topic")
	defer os.Unsetenv("SNS_TOPIC_ARN")

	nir := &nodeIssueReportv1alpha1.NodeIssueReport{
		ObjectMeta: metav1.ObjectMeta{Name: "nir-1", Namespace: "default"},
		Spec: nodeIssueReportv1alpha1.NodeIssueReportSpec{
			NodeName: "node-1",
			Phase:    nodeIssueReportv1alpha1.PhaseNone,
		},
	}

	// Create a real AwsOperator with a dummy config so snscli is initialized (non-nil)
	dummyOp := awspkg.NewAwsOperator(aws.Config{Region: "us-east-1"})

	t.Run("DryRun=true returns true", func(t *testing.T) {
		entry := &nodeIssueReportv1alpha1.ToleranceConfigEntry{
			DryRun: true,
		}
		ctrl := &NIRController{
			awsOperator: dummyOp,
			logger:      *log.WithField("component", "test"),
		}
		got := ctrl.isDryRun(entry, nir, "reboot")
		if !got {
			t.Error("isDryRun() = false, want true when DryRun=true")
		}
	})

	t.Run("DryRun=false returns false", func(t *testing.T) {
		entry := &nodeIssueReportv1alpha1.ToleranceConfigEntry{
			DryRun: false,
		}
		ctrl := &NIRController{
			awsOperator: dummyOp,
			logger:      *log.WithField("component", "test"),
		}
		got := ctrl.isDryRun(entry, nir, "reboot")
		if got {
			t.Error("isDryRun() = true, want false when DryRun=false")
		}
	})
}

func TestIsNodeReady(t *testing.T) {
	tests := []struct {
		name       string
		conditions []corev1.NodeCondition
		want       bool
	}{
		{
			name:       "Ready=True returns true",
			conditions: []corev1.NodeCondition{readyCondition(corev1.ConditionTrue)},
			want:       true,
		},
		{
			name:       "Ready=False returns false",
			conditions: []corev1.NodeCondition{readyCondition(corev1.ConditionFalse)},
			want:       false,
		},
		{
			name:       "Ready=Unknown returns false",
			conditions: []corev1.NodeCondition{readyCondition(corev1.ConditionUnknown)},
			want:       false,
		},
		{
			name:       "no Ready condition returns false",
			conditions: []corev1.NodeCondition{},
			want:       false,
		},
	}

	ctrl := &NIRController{
		logger: *log.WithField("component", "test"),
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &corev1.Node{
				Status: corev1.NodeStatus{Conditions: tt.conditions},
			}
			got := ctrl.isNodeReady(node)
			if got != tt.want {
				t.Errorf("isNodeReady() = %v, want %v", got, tt.want)
			}
		})
	}
}
