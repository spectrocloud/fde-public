package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfake "k8s.io/client-go/kubernetes/fake"

	"spectrocloud.com/nodeprep/api/v1alpha1"
)

const vgpuCreatableFixture = `ID    : vGPU Name
1542  : NVIDIA RTX Pro 6000 Blackwell DC-48C
1575  : NVIDIA RTX Pro 6000 Blackwell DC-2-48C
`

const vgpuSMIRegular = `GPU 00000000:B2:00.0
    vGPU Type ID                          : 0x606
        Name                              : NVIDIA RTX Pro 6000 Blackwell DC-48C
        GPU Instance Profile ID           : N/A
        Max Instances                     : 2
`

const vgpuSMIMIG = `GPU 00000000:B2:00.0
    vGPU Type ID                          : 0x627
        Name                              : NVIDIA RTX Pro 6000 Blackwell DC-2-48C
        GPU Instance Profile ID           : 35
        Max Instances                     : 2
`

func vgpuRoots(t *testing.T) string {
	t.Helper()
	old := sysBusPCIRoot
	sysBusPCIRoot = t.TempDir()
	t.Cleanup(func() { sysBusPCIRoot = old })
	return sysBusPCIRoot
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// addVGPUGPU creates a parent GPU with n VFs. creatable is written to every
// VF; an empty creatable simulates an MDEV-era GPU. current is the initial
// current_vgpu_type value.
func addVGPUGPU(t *testing.T, root, parent string, n, numvfs int, creatable, current string) []string {
	t.Helper()
	base := filepath.Join(root, parent)
	writeFile(t, filepath.Join(base, "vendor"), "0x10de\n")
	writeFile(t, filepath.Join(base, "device"), "0x2bb5\n")
	writeFile(t, filepath.Join(base, "class"), "0x030200\n")
	if err := os.Symlink("/sys/bus/pci/drivers/nvidia", filepath.Join(base, "driver")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(base, "sriov_totalvfs"), fmt.Sprintf("%d\n", n))
	writeFile(t, filepath.Join(base, "sriov_numvfs"), fmt.Sprintf("%d\n", numvfs))

	var vfs []string
	for i := 0; i < n; i++ {
		vf := fmt.Sprintf("0000:b2:00.%d", i+2)
		vfDir := filepath.Join(root, vf)
		writeFile(t, filepath.Join(vfDir, "vendor"), "0x10de\n")
		writeFile(t, filepath.Join(vfDir, "device"), "0x2bb6\n")
		writeFile(t, filepath.Join(vfDir, "class"), "0x030200\n")
		writeFile(t, filepath.Join(vfDir, "physfn"), "")
		if err := os.Symlink("/sys/bus/pci/drivers/nvidia", filepath.Join(vfDir, "driver")); err != nil {
			t.Fatal(err)
		}
		if creatable != "" {
			writeFile(t, filepath.Join(vfDir, vgpuCreatableFile), creatable)
		}
		writeFile(t, filepath.Join(vfDir, vgpuCurrentFile), current)
		if err := os.Symlink(vfDir, filepath.Join(base, fmt.Sprintf("virtfn%d", i))); err != nil {
			t.Fatal(err)
		}
		vfs = append(vfs, vf)
	}
	return vfs
}

func vgpuPodFixture() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vgpu-manager",
			Namespace: vgpuManagerNamespace,
			Labels:    map[string]string{"app": "nvidia-vgpu-manager-daemonset"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-1",
			Containers: []corev1.Container{{Name: "vgpu-manager"}},
		},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

type vgpuExec struct {
	inventory string
	migOut    func() string
	calls     []string
	onExec    func(args []string)
}

func (e *vgpuExec) fn(_ context.Context, _, _, _ string, args []string) (string, error) {
	joined := strings.Join(args, " ")
	e.calls = append(e.calls, joined)
	if e.onExec != nil {
		e.onExec(args)
	}
	switch joined {
	case "nvidia-smi vgpu -s -v":
		return e.inventory, nil
	case "nvidia-smi mig -lgi":
		if e.migOut != nil {
			return e.migOut(), nil
		}
		return "No MIG-enabled devices found.\n", nil
	case "nvidia-smi -mig 1":
		return "", nil
	case "nvidia-smi mig -cgi 35,35 -C":
		return "", nil
	}
	return "", fmt.Errorf("unexpected exec: %v", args)
}

func vgpuTestAgent(t *testing.T, node *corev1.Node, pod *corev1.Pod, exec podExecFunc) (*Agent, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	objs := []runtime.Object{node}
	if pod != nil {
		objs = append(objs, pod)
	}
	client := clientfake.NewSimpleClientset(objs...)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nodePrepsGVR: "NodePrepList"})
	npU := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": v1alpha1.GroupName + "/" + v1alpha1.Version,
		"kind":       v1alpha1.NodePrepKind,
		"metadata":   map[string]interface{}{"name": node.Name},
		"status":     map[string]interface{}{"phase": string(v1alpha1.PhaseReady)},
	}}
	if _, err := dyn.Resource(nodePrepsGVR).Create(context.Background(), npU, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	a := &Agent{client: client, dyn: dyn, nodeName: node.Name, hostMutations: true, podExecFn: exec}
	return a, dyn
}

func vgpuProfile(vgpuType string) *v1alpha1.NodePrepProfile {
	p := ptProfile("10de:2bb5")
	p.Spec.DevicePassthrough.SetVGPUs = true
	p.Spec.DevicePassthrough.VGPUType = vgpuType
	return p
}

func readCurrent(t *testing.T, vf string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(sysBusPCIRoot, vf, vgpuCurrentFile))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestParseVGPUSMI(t *testing.T) {
	infos := parseVGPUSMI(vgpuSMIRegular)
	info, ok := infos["b2:00.0"]
	if !ok || len(info.types) != 1 {
		t.Fatalf("parsed = %+v", infos)
	}
	got := info.types[0]
	if got.Name != "NVIDIA RTX Pro 6000 Blackwell DC-48C" || got.TypeID != 1542 || got.MIGProfileID != 0 || got.MaxInstances != 2 {
		t.Fatalf("regular type parsed = %+v", got)
	}
	infos = parseVGPUSMI(vgpuSMIMIG)
	got = infos["b2:00.0"].types[0]
	if got.MIGProfileID != 35 || got.TypeID != 1575 || got.MaxInstances != 2 {
		t.Fatalf("MIG type parsed = %+v", got)
	}
}

func TestParseCreatableTypes(t *testing.T) {
	root := vgpuRoots(t)
	vfs := addVGPUGPU(t, root, "0000:b2:00.0", 2, 2, vgpuCreatableFixture, "0\n")
	list, err := readCreatableTypes(vfs[0])
	if err != nil {
		t.Fatal(err)
	}
	ct, ok := matchCreatableType(list, "DC-48C")
	if !ok || ct.ID != 1542 {
		t.Fatalf("match DC-48C = %+v,%v", ct, ok)
	}
	if _, ok := matchCreatableType(list, "DC-48"); ok {
		t.Fatal("partial shorthand must not match")
	}
}

// Regular type: Max Instances decides the VF count; the first two VFs get the
// type, the rest are forced to 0.
func TestReconcileVGPURegular(t *testing.T) {
	root := vgpuRoots(t)
	vfs := addVGPUGPU(t, root, "0000:b2:00.0", 4, 4, vgpuCreatableFixture, "0\n")
	exec := &vgpuExec{inventory: vgpuSMIRegular}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	a, dyn := vgpuTestAgent(t, node, vgpuPodFixture(), exec.fn)
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}

	a.reconcileVGPU(context.Background(), np, vgpuProfile("DC-48C"), "boot-1")

	if got := readCurrent(t, vfs[0]); got != "1542" {
		t.Fatalf("VF0 = %q, want 1542", got)
	}
	if got := readCurrent(t, vfs[1]); got != "1542" {
		t.Fatalf("VF1 = %q, want 1542", got)
	}
	for _, vf := range vfs[2:] {
		if got := readCurrent(t, vf); got != "0" {
			t.Fatalf("%s = %q, want 0", vf, got)
		}
	}
	for _, c := range exec.calls {
		if strings.Contains(c, "-mig") || strings.Contains(c, "mig -cgi") {
			t.Fatalf("regular type must not touch MIG: %v", exec.calls)
		}
	}
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonVGPUConfigured || np.Status.VGPU.DesiredInstances != 2 {
		t.Fatalf("status = %+v", np.Status.VGPU)
	}
	if k8sutilCondition(dyn, "node-1", v1alpha1.ConditionVGPUConfigured) != "True" {
		t.Fatal("VGPUConfigured condition is not True")
	}
}

// MIG-backed type: the first pass enables MIG and requests the GIs; the next
// pass sees the instances and writes the type ID.
func TestReconcileVGPUMIG(t *testing.T) {
	root := vgpuRoots(t)
	vfs := addVGPUGPU(t, root, "0000:b2:00.0", 4, 4, vgpuCreatableFixture, "0\n")
	migExists := false
	exec := &vgpuExec{
		inventory: vgpuSMIMIG,
		migOut: func() string {
			if migExists {
				return "GPU instance ID   Instance Name   Compute Instance\n    1                 MIG 2g.48gb     ...\n"
			}
			return "No MIG-enabled devices found.\n"
		},
		onExec: func(args []string) {
			if strings.Join(args, " ") == "nvidia-smi mig -cgi 35,35 -C" {
				migExists = true
			}
		},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	a, _ := vgpuTestAgent(t, node, vgpuPodFixture(), exec.fn)
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	profile := vgpuProfile("DC-2-48C")

	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonConfiguringMIG {
		t.Fatalf("first pass status = %+v", np.Status.VGPU)
	}
	if got := readCurrent(t, vfs[0]); got != "0" {
		t.Fatalf("first pass must not set a type, got %q", got)
	}
	for _, want := range []string{"nvidia-smi mig -lgi", "nvidia-smi -mig 1", "nvidia-smi mig -cgi 35,35 -C"} {
		found := false
		for _, c := range exec.calls {
			if c == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing exec %q in %v", want, exec.calls)
		}
	}

	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonVGPUConfigured {
		t.Fatalf("second pass status = %+v", np.Status.VGPU)
	}
	if got := readCurrent(t, vfs[0]); got != "1575" {
		t.Fatalf("VF0 = %q, want 1575", got)
	}
	if got := readCurrent(t, vfs[1]); got != "1575" {
		t.Fatalf("VF1 = %q, want 1575", got)
	}
	if got := readCurrent(t, vfs[2]); got != "0" {
		t.Fatalf("VF2 = %q, want 0", got)
	}
	migRuns := 0
	for _, c := range exec.calls {
		if c == "nvidia-smi -mig 1" {
			migRuns++
		}
	}
	if migRuns != 1 {
		t.Fatalf("-mig 1 ran %d times, want once across both passes", migRuns)
	}
}

func TestReconcileVGPUWaitsForVFs(t *testing.T) {
	root := vgpuRoots(t)
	addVGPUGPU(t, root, "0000:b2:00.0", 4, 2, vgpuCreatableFixture, "0\n")
	exec := &vgpuExec{inventory: vgpuSMIRegular}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	a, _ := vgpuTestAgent(t, node, vgpuPodFixture(), exec.fn)
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}

	a.reconcileVGPU(context.Background(), np, vgpuProfile("DC-48C"), "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonWaitingForVFs {
		t.Fatalf("status = %+v", np.Status.VGPU)
	}
	if len(exec.calls) != 0 {
		t.Fatalf("no pod exec expected while VFs are missing: %v", exec.calls)
	}
}

func TestReconcileVGPUWaitsForTaint(t *testing.T) {
	root := vgpuRoots(t)
	addVGPUGPU(t, root, "0000:b2:00.0", 4, 4, vgpuCreatableFixture, "0\n")
	exec := &vgpuExec{inventory: vgpuSMIRegular}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	node.Spec.Taints = []corev1.Taint{{Key: v1alpha1.TaintKey, Effect: corev1.TaintEffectNoSchedule}}
	a, _ := vgpuTestAgent(t, node, vgpuPodFixture(), exec.fn)
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}

	a.reconcileVGPU(context.Background(), np, vgpuProfile("DC-48C"), "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonWaitingForTaint {
		t.Fatalf("status = %+v", np.Status.VGPU)
	}
	if len(exec.calls) != 0 {
		t.Fatalf("no pod exec expected under the taint: %v", exec.calls)
	}
}

func TestReconcileVGPUWaitsForManagerPod(t *testing.T) {
	root := vgpuRoots(t)
	addVGPUGPU(t, root, "0000:b2:00.0", 4, 4, vgpuCreatableFixture, "0\n")
	exec := &vgpuExec{inventory: vgpuSMIRegular}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	a, _ := vgpuTestAgent(t, node, nil, exec.fn)
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}

	a.reconcileVGPU(context.Background(), np, vgpuProfile("DC-48C"), "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonWaitingForVGPUManager {
		t.Fatalf("status = %+v", np.Status.VGPU)
	}
	if len(exec.calls) != 0 {
		t.Fatalf("no pod exec expected without the manager: %v", exec.calls)
	}
}

func TestReconcileVGPUUnsupportedMDEV(t *testing.T) {
	root := vgpuRoots(t)
	addVGPUGPU(t, root, "0000:b2:00.0", 4, 4, "", "0\n")
	exec := &vgpuExec{inventory: vgpuSMIRegular}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	a, _ := vgpuTestAgent(t, node, vgpuPodFixture(), exec.fn)
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}

	a.reconcileVGPU(context.Background(), np, vgpuProfile("DC-48C"), "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonVGPUUnsupported {
		t.Fatalf("status = %+v", np.Status.VGPU)
	}
	if len(exec.calls) != 0 {
		t.Fatalf("no pod exec expected for an MDEV GPU: %v", exec.calls)
	}
}

func k8sutilCondition(dyn *dynamicfake.FakeDynamicClient, name, typ string) string {
	u, err := dyn.Resource(nodePrepsGVR).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, cnd := range conds {
		m, ok := cnd.(map[string]interface{})
		if !ok {
			continue
		}
		if m["type"] == typ {
			if s, ok := m["status"].(string); ok {
				return s
			}
		}
	}
	return ""
}

// Once the intended VFs carry the type, a later pass must not re-read
// creatable_vgpu_types (the driver may stop listing types on an active VF).
func TestReconcileVGPURegularIdempotent(t *testing.T) {
	root := vgpuRoots(t)
	vfs := addVGPUGPU(t, root, "0000:b2:00.0", 4, 4, vgpuCreatableFixture, "0\n")
	exec := &vgpuExec{inventory: vgpuSMIRegular}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	a, _ := vgpuTestAgent(t, node, vgpuPodFixture(), exec.fn)
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	profile := vgpuProfile("DC-48C")

	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonVGPUConfigured {
		t.Fatalf("first pass = %+v", np.Status.VGPU)
	}

	// A configured VF may stop listing the type; the idempotent pass must
	// converge without consulting creatable_vgpu_types.
	for _, vf := range vfs {
		writeFile(t, filepath.Join(sysBusPCIRoot, vf, vgpuCreatableFile), "ID    : vGPU Name\n")
	}
	callsBefore := len(exec.calls)
	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonVGPUConfigured {
		t.Fatalf("idempotent pass = %+v", np.Status.VGPU)
	}
	if len(exec.calls) != callsBefore {
		t.Fatalf("idempotent pass must not need new execs, calls=%v", exec.calls)
	}
	for i, vf := range vfs {
		want := "0"
		if i < 2 {
			want = "1542"
		}
		if got := readCurrent(t, vf); got != want {
			t.Fatalf("%s = %q, want %q", vf, got, want)
		}
	}
}

func TestVGPUHasOtherType(t *testing.T) {
	if vgpuHasOtherType(map[string]string{"a": "0", "b": "1542"}, 1542) {
		t.Fatal("all desired/zero must not count as a change")
	}
	if !vgpuHasOtherType(map[string]string{"a": "1542", "b": "1575"}, 1542) {
		t.Fatal("a different active type must count as a change")
	}
	if vgpuHasOtherType(map[string]string{"a": ""}, 1542) {
		t.Fatal("empty reads must not count as a change")
	}
}

// The type-swap flow: a different active type requires admission, drains,
// evicts the per-node vgpu-manager, waits for the new manager and recreated
// VFs, then hands over to the normal configuration flow.
func TestVGPUTypeChangeSwap(t *testing.T) {
	root := vgpuRoots(t)
	vfs := addVGPUGPU(t, root, "0000:b2:00.0", 4, 4, vgpuCreatableFixture, "1542\n")
	migCreated := false
	exec := &vgpuExec{
		inventory: vgpuSMIMIG,
		migOut: func() string {
			if migCreated {
				return "GPU instance ID   Instance Name\n    1                 MIG 2g.48gb\n"
			}
			return "No MIG-enabled devices found.\n"
		},
		onExec: func(args []string) {
			if strings.Join(args, " ") == "nvidia-smi mig -cgi 35,35 -C" {
				migCreated = true
			}
		},
	}
	pod := vgpuPodFixture()
	pod.UID = types.UID("old-uid")
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	a, _ := vgpuTestAgent(t, node, pod, exec.fn)
	drained := false
	a.vgpuDrainFn = func(context.Context, *v1alpha1.NodePrep, *v1alpha1.NodePrepProfile) (bool, string, error) {
		drained = true
		return true, "node drain complete", nil
	}
	profile := vgpuProfile("DC-2-48C")
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}

	// Detection without admission: mark the change and wait.
	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if np.Annotations[v1alpha1.VGPUChangeAnnotation] != "DC-2-48C" {
		t.Fatalf("change annotation = %v", np.Annotations)
	}
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonWaitingForAdmission {
		t.Fatalf("admission wait state = %+v", np.Status.VGPU)
	}
	if drained {
		t.Fatal("must not drain before admission")
	}

	// Admitted: drain, then evict the old manager.
	np.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionVGPUChangeAdmitted, Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonAdmitted, LastTransitionTime: metav1.Now(),
	}}
	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if !drained {
		t.Fatal("admitted change must drain")
	}
	if got := np.Annotations[v1alpha1.VGPUChangeStateAnnotation]; got != vgpuChangeStateEvicting {
		t.Fatalf("state = %q, want evicting (annotations=%v)", got, np.Annotations)
	}
	if got := np.Annotations[v1alpha1.VGPUManagerEvictedAnnotation]; got != "old-uid" {
		t.Fatalf("evicted UID = %q", got)
	}
	if p, _ := a.findVGPUManagerPod(context.Background()); p != nil {
		t.Fatalf("old manager pod still present: %s", p.Name)
	}

	// Old pod gone -> wait for a new manager.
	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if got := np.Annotations[v1alpha1.VGPUChangeStateAnnotation]; got != vgpuChangeStateWaitingManager {
		t.Fatalf("state = %q, want waiting-manager", got)
	}

	// New manager Ready -> wait for recreated VFs.
	newPod := vgpuPodFixture()
	newPod.Name = "vgpu-manager-new"
	newPod.UID = types.UID("new-uid")
	if _, err := a.client.CoreV1().Pods(vgpuManagerNamespace).Create(context.Background(), newPod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if got := np.Annotations[v1alpha1.VGPUChangeStateAnnotation]; got != vgpuChangeStateWaitingVFs {
		t.Fatalf("state = %q, want waiting-vfs", got)
	}

	// The reset cleared the VF types; the normal MIG flow may now run.
	for _, vf := range vfs {
		writeFile(t, filepath.Join(root, vf, vgpuCurrentFile), "0\n")
	}
	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if got := np.Annotations[v1alpha1.VGPUChangeStateAnnotation]; got != vgpuChangeStateConfiguring {
		t.Fatalf("state = %q, want configuring", got)
	}

	// Normal MIG setup runs, then the next pass writes the type and releases
	// the swap window.
	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonConfiguringMIG || !migCreated {
		t.Fatalf("MIG setup state = %+v created=%v", np.Status.VGPU, migCreated)
	}
	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonVGPUConfigured {
		t.Fatalf("final state = %+v", np.Status.VGPU)
	}
	if np.Annotations[v1alpha1.VGPUChangeAnnotation] != "" || np.Annotations[v1alpha1.VGPUChangeStateAnnotation] != "" {
		t.Fatalf("swap annotations not cleared: %v", np.Annotations)
	}
	if got := readCurrent(t, vfs[0]); got != "1575" {
		t.Fatalf("VF0 after swap = %q, want 1575", got)
	}
	if got := readCurrent(t, vfs[2]); got != "0" {
		t.Fatalf("VF2 after swap = %q, want 0", got)
	}
}

func TestVGPUChangeInProgress(t *testing.T) {
	if vGPUChangeInProgress(nil) {
		t.Fatal("nil NodePrep is not a change")
	}
	np := &v1alpha1.NodePrep{}
	if vGPUChangeInProgress(np) {
		t.Fatal("empty NodePrep is not a change")
	}
	np.Annotations = map[string]string{v1alpha1.VGPUChangeAnnotation: "DC-2-48C"}
	if !vGPUChangeInProgress(np) {
		t.Fatal("change annotation must hold the cordon")
	}
	np.Annotations = map[string]string{v1alpha1.VGPUChangeStateAnnotation: "waiting-vfs"}
	if !vGPUChangeInProgress(np) {
		t.Fatal("swap state must hold the cordon")
	}
}

func TestCountGPUs(t *testing.T) {
	phys, virt := countGPUs([]v1alpha1.GpuStatus{
		{PCI: "0000:b2:00.0"},
		{PCI: "0000:b2:00.2", Virtual: true},
		{PCI: "0000:b2:00.3", Virtual: true},
	})
	if phys != 1 || virt != 2 {
		t.Fatalf("countGPUs = %d physical, %d virtual; want 1/2", phys, virt)
	}
}

// vGPU orchestration only manages GPUs listed in deviceIDs; without IDs it
// reports the missing requirement instead of looking at every GPU.
func TestReconcileVGPURequiresDeviceIDs(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	a, _ := vgpuTestAgent(t, node, nil, func(context.Context, string, string, string, []string) (string, error) {
		t.Fatal("no pod exec expected without deviceIDs")
		return "", nil
	})
	profile := vgpuProfile("DC-2-48C")
	profile.Spec.DevicePassthrough.DeviceIDs = nil
	np := &v1alpha1.NodePrep{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}

	a.reconcileVGPU(context.Background(), np, profile, "boot-1")
	if np.Status.VGPU == nil || np.Status.VGPU.State != v1alpha1.ReasonMissingDeviceIDs {
		t.Fatalf("status = %+v, want MissingDeviceIDs", np.Status.VGPU)
	}
}
