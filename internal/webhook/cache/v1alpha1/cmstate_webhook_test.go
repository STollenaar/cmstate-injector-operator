package v1alpha1

import (
	"context"
	"encoding/json"
	"testing"

	cachev1alpha1 "github.com/stollenaar/cmstate-injector-operator/api/v1alpha1"
	v1admission "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	ns        = "discordbots"
	tmplName  = "vault-aws-agent"
	targetAnn = "vault.hashicorp.com/agent-configmap"
	roleAnn   = "vault.hashicorp.com/aws-role"
)

func testTemplate() *cachev1alpha1.CMTemplate {
	t := &cachev1alpha1.CMTemplate{ObjectMeta: metav1.ObjectMeta{Name: tmplName}}
	t.Spec.Template.TargetAnnotation = targetAnn
	t.Spec.Template.AnnotationReplace = map[string]string{
		roleAnn:                    "{aws_role_name}",
		"vault.hashicorp.com/role": "{internal_role_name}",
	}
	t.Spec.Template.CMTemplate = map[string]string{"config.hcl": `aws/creds/{aws_role_name}`}
	return t
}

func newHook(t *testing.T, objs ...client.Object) (*cmStateCreator, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := cachev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return &cmStateCreator{Client: c}, c
}

func botPod(generateName, role string, extra map[string]string) *corev1.Pod {
	ann := map[string]string{
		"cache.spicedelver.me/cmtemplate": tmplName,
		"vault.hashicorp.com/role":        "internal-app",
		roleAnn:                           role,
	}
	for k, v := range extra {
		ann[k] = v
	}
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{GenerateName: generateName, Namespace: ns, Annotations: ann},
	}
}

func admit(t *testing.T, hook *cmStateCreator, op v1admission.Operation, pod *corev1.Pod) admission.Response {
	t.Helper()
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}
	req := admission.Request{AdmissionRequest: v1admission.AdmissionRequest{Operation: op}}
	if op == v1admission.Delete {
		req.OldObject.Raw = raw
	} else {
		req.Object.Raw = raw
	}
	return hook.Handle(context.Background(), req)
}

// targetFromPatch returns the target annotation value the webhook patched in.
func targetFromPatch(t *testing.T, resp admission.Response) string {
	t.Helper()
	if !resp.Allowed {
		t.Fatalf("pod not allowed: %v", resp.Result)
	}
	for _, p := range resp.Patches {
		if p.Path == "/metadata/annotations/vault.hashicorp.com~1agent-configmap" {
			return p.Value.(string)
		}
	}
	t.Fatalf("no %s patch in %+v", targetAnn, resp.Patches)
	return ""
}

func getState(t *testing.T, c client.Client, name string) *cachev1alpha1.CMState {
	t.Helper()
	s := &cachev1alpha1.CMState{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, s); err != nil {
		t.Fatalf("get cmstate %s: %v", name, err)
	}
	return s
}

func TestDifferentRolesGetSeparateCMStates(t *testing.T) {
	hook, c := newHook(t, testTemplate())

	stats := targetFromPatch(t, admit(t, hook, v1admission.Create, botPod("statisticsbot-abc-", "StatisticsbotRole", nil)))
	copy := targetFromPatch(t, admit(t, hook, v1admission.Create, botPod("copypastabotv2-def-", "CopypastabotRole", nil)))

	if stats == copy {
		t.Fatalf("both roles share CMState %q", stats)
	}
	if got := getState(t, c, stats).Labels[roleAnn]; got != "StatisticsbotRole" {
		t.Errorf("statisticsbot CMState role label = %q", got)
	}
	if got := getState(t, c, copy).Labels[roleAnn]; got != "CopypastabotRole" {
		t.Errorf("copypastabot CMState role label = %q", got)
	}
}

func TestSameRoleSharesCMStateAndJoinsAudience(t *testing.T) {
	hook, c := newHook(t, testTemplate())

	first := targetFromPatch(t, admit(t, hook, v1admission.Create, botPod("statisticsbot-old-", "StatisticsbotRole", nil)))
	// A rollout's new ReplicaSet: same role, new generateName.
	second := targetFromPatch(t, admit(t, hook, v1admission.Create, botPod("statisticsbot-new-", "StatisticsbotRole", nil)))
	// Another replica of the same ReplicaSet must not be added twice.
	targetFromPatch(t, admit(t, hook, v1admission.Create, botPod("statisticsbot-new-", "StatisticsbotRole", nil)))

	if first != second {
		t.Fatalf("same role got different CMStates %q and %q", first, second)
	}
	aud := getState(t, c, first).Spec.Audience
	if len(aud) != 2 || aud[0].Name != "statisticsbot-old-" || aud[1].Name != "statisticsbot-new-" {
		t.Fatalf("audience = %+v, want old- and new- once each", aud)
	}
}

func TestDeleteDrainsLegacyCMState(t *testing.T) {
	legacy := &cachev1alpha1.CMState{
		ObjectMeta: metav1.ObjectMeta{Name: legacyName(tmplName), Namespace: ns},
		Spec: cachev1alpha1.CMStateSpec{
			CMTemplate: tmplName,
			Audience:   []cachev1alpha1.CMAudience{{Kind: "Pod", Name: "copypastabotv2-def-"}},
		},
	}
	hook, c := newHook(t, testTemplate(), legacy)

	// A pod admitted by the old webhook carries the legacy name as its target and
	// has no owner, so it is removed from the audience on delete.
	pod := botPod("copypastabotv2-def-", "CopypastabotRole", map[string]string{targetAnn: legacyName(tmplName)})
	if resp := admit(t, hook, v1admission.Delete, pod); !resp.Allowed {
		t.Fatalf("delete not allowed: %v", resp.Result)
	}
	if aud := getState(t, c, legacyName(tmplName)).Spec.Audience; len(aud) != 0 {
		t.Fatalf("legacy audience not drained: %+v", aud)
	}
}

func TestGenerateNameIsStableAndValid(t *testing.T) {
	tmpl := testTemplate()
	a := generateName(tmpl, map[string]string{roleAnn: "stockbotRole", "vault.hashicorp.com/role": "internal-app"})
	b := generateName(tmpl, map[string]string{"vault.hashicorp.com/role": "internal-app", roleAnn: "stockbotRole", "unrelated": "x"})
	if a != b {
		t.Fatalf("name depends on map order or unrelated annotations: %q vs %q", a, b)
	}
	if len(a) > 63 {
		t.Fatalf("name too long for a label value: %q", a)
	}
	empty := &cachev1alpha1.CMTemplate{ObjectMeta: metav1.ObjectMeta{Name: tmplName}}
	if got := generateName(empty, nil); got != legacyName(tmplName) {
		t.Fatalf("template without AnnotationReplace = %q, want legacy %q", got, legacyName(tmplName))
	}
}

func TestDeleteKeepsAudienceOnlyWhileOwnerRuns(t *testing.T) {
	now := metav1.Now()
	for name, tc := range map[string]struct {
		replicas int32
		deleting bool
		want     int
	}{
		"running":       {replicas: 2, want: 1},
		"scaled down":   {replicas: 0, want: 0},
		"being deleted": {replicas: 2, deleting: true, want: 0},
	} {
		t.Run(name, func(t *testing.T) {
			rs := &appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "bot-abc", Namespace: ns},
				Spec:       appsv1.ReplicaSetSpec{Replicas: &tc.replicas},
			}
			if tc.deleting {
				rs.DeletionTimestamp = &now
				rs.Finalizers = []string{metav1.FinalizerDeleteDependents}
			}
			hook, c := newHook(t, testTemplate(), rs)

			pod := botPod("bot-abc-", "BotRole", nil)
			pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name}}
			target := targetFromPatch(t, admit(t, hook, v1admission.Create, pod))
			pod.Annotations[targetAnn] = target

			if resp := admit(t, hook, v1admission.Delete, pod); !resp.Allowed {
				t.Fatalf("delete not allowed: %v", resp.Result)
			}
			if aud := getState(t, c, target).Spec.Audience; len(aud) != tc.want {
				t.Fatalf("audience = %+v, want %d entries", aud, tc.want)
			}
		})
	}
}
