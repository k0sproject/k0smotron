//go:build e2e

/*
Copyright 2026.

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

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiframework "sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	cpv1beta1 "github.com/k0sproject/k0smotron/v2/api/controlplane/v1beta1"
	"github.com/k0sproject/k0smotron/v2/e2e/util"
)

// TestEtcdLeaderBench is not a pass/fail test: it rolls out a control plane several times and
// records how disruptive each rollout is for etcd and the workload apiserver. The numbers are
// written as JSON so two controller builds can be compared (see hack/etcd-leader-bench.sh).
//
// It runs on Docker (CAPD) and reaches etcd on every node with docker exec.
//
// Environment:
//   - BENCH_ROLLOUTS: number of rollouts to measure (default 2).
//   - BENCH_REPLICAS: control plane replicas (default 5).
//   - BENCH_K0S_DOWNLOAD_URL: k0s binary for every node (default: a k0s build reporting
//     status.isLeader on its EtcdMembers, which the leader-aware selection needs).
//   - BENCH_VARIANT:  label stored in the result, e.g. "base" or "candidate".
//   - BENCH_OUTPUT:   result file (default <artifacts>/etcd-bench/<variant>-<timestamp>.json).
//   - BENCH_FORCE_LEADER_ON_OLDEST=true: before every removal, move the etcd leadership to the
//     oldest machine still to be replaced. That is the machine picked by age only, so it forces the
//     worst case of an age based selection: it removes the leader every time.
//
// defaultK0sDownloadURL is a k0s build whose EtcdMembers report status.isLeader. It is hosted on
// ttl.sh, so it expires and has to be pushed again.
const defaultK0sDownloadURL = "https://ttl.sh/v2/apedriza/k0s-is-leader/blobs/sha256:bffa10c8bc3143d0e0940fde7aa0b961d6b503f3e2238198a3411ea56074f3ca"

func TestEtcdLeaderBench(t *testing.T) {
	setupAndRun(t, etcdLeaderBenchSpec)
}

type rolloutResult struct {
	Rollout int `json:"rollout"`
	// DurationSeconds goes from the spec change until every control plane machine is up to date and
	// the replaced machines are gone.
	DurationSeconds float64 `json:"durationSeconds"`
	// LeaderChanges counts the times the observed etcd leader moved to another member.
	LeaderChanges int `json:"leaderChanges"`
	// TermDelta is the raft term increase: it also counts elections that happened between two
	// samples and failed elections.
	TermDelta uint64 `json:"termDelta"`
	// ForcedTransfers counts the leadership moves made by the test itself (BENCH_FORCE_LEADER_ON_OLDEST).
	// Each one raises the term too.
	ForcedTransfers int `json:"forcedTransfers"`
	// Elections is TermDelta without the forced transfers: the elections the rollout caused.
	Elections uint64 `json:"elections"`
	// NoLeaderSamples counts etcd samples where no member reported a leader.
	NoLeaderSamples int `json:"noLeaderSamples"`
	EtcdSamples     int `json:"etcdSamples"`

	ProbeTotal  int     `json:"probeTotal"`
	ProbeErrors int     `json:"probeErrors"`
	ProbeP50Ms  float64 `json:"probeP50Ms"`
	ProbeP99Ms  float64 `json:"probeP99Ms"`
	ProbeMaxMs  float64 `json:"probeMaxMs"`
}

type benchResult struct {
	Variant string    `json:"variant"`
	Started time.Time `json:"started"`
	// LeaderInfoAvailable tells whether the workload k0s reports status.isLeader on its EtcdMembers.
	LeaderInfoAvailable bool            `json:"leaderInfoAvailable"`
	ForceLeaderOnOldest bool            `json:"forceLeaderOnOldest"`
	Rollouts            []rolloutResult `json:"rollouts"`
}

func etcdLeaderBenchSpec(t *testing.T) {
	testName := "etcd-leader-bench"

	rollouts := 2
	if v := os.Getenv("BENCH_ROLLOUTS"); v != "" {
		n, err := strconv.Atoi(v)
		require.NoError(t, err, "invalid BENCH_ROLLOUTS")
		rollouts = n
	}
	replicas := 5
	if v := os.Getenv("BENCH_REPLICAS"); v != "" {
		n, err := strconv.Atoi(v)
		require.NoError(t, err, "invalid BENCH_REPLICAS")
		replicas = n
	}
	variant := os.Getenv("BENCH_VARIANT")
	if variant == "" {
		variant = "unknown"
	}

	namespace, _ := util.SetupSpecNamespace(ctx, testName, bootstrapClusterProxy, artifactFolder)
	clusterName := fmt.Sprintf("%s-%s", testName, capiutil.RandomString(6))

	workloadClusterTemplate := clusterctl.ConfigCluster(ctx, clusterctl.ConfigClusterInput{
		ClusterctlConfigPath:     clusterctlConfigPath,
		KubeconfigPath:           bootstrapClusterProxy.GetKubeconfigPath(),
		Flavor:                   "recreate",
		Namespace:                namespace.Name,
		ClusterName:              clusterName,
		KubernetesVersion:        e2eConfig.MustGetVariable(KubernetesVersion),
		ControlPlaneMachineCount: new(int64(replicas)),
		InfrastructureProvider:   "docker",
		LogFolder:                filepath.Join(artifactFolder, "clusters", bootstrapClusterProxy.GetName()),
		ClusterctlVariables: map[string]string{
			"CLUSTER_NAME": clusterName,
			"NAMESPACE":    namespace.Name,
		},
	})
	require.NotNil(t, workloadClusterTemplate)

	// The candidate only picks followers first if k0s reports status.isLeader on the EtcdMembers,
	// which needs a k0s build that has it. Set from the start so every node runs the same binary.
	if url := envOr("BENCH_K0S_DOWNLOAD_URL", defaultK0sDownloadURL); url != "" {
		fmt.Printf("BENCH: nodes download k0s from %s\n", url)
		var err error
		workloadClusterTemplate, err = withK0sDownloadURL(workloadClusterTemplate, url)
		require.NoError(t, err)
	}

	require.Eventually(t, func() bool {
		return bootstrapClusterProxy.CreateOrUpdate(ctx, workloadClusterTemplate) == nil
	}, 10*time.Second, 1*time.Second, "Failed to apply the cluster template")

	cluster, err := util.DiscoveryAndWaitForCluster(ctx, capiframework.DiscoveryAndWaitForClusterInput{
		Getter:    bootstrapClusterProxy.GetClient(),
		Namespace: namespace.Name,
		Name:      clusterName,
	}, util.GetInterval(e2eConfig, testName, "wait-cluster"))
	require.NoError(t, err)

	t.Cleanup(func() {
		util.DumpSpecResourcesAndCleanup(
			ctx,
			bootstrapClusterProxy,
			artifactFolder,
			namespace,
			cancelWatches,
			cluster,
			util.GetInterval(e2eConfig, testName, "wait-delete-cluster"),
			skipCleanup,
			clusterctlConfigPath,
		)
	})

	controlPlane, err := util.DiscoveryAndWaitForControlPlaneInitialized(ctx, capiframework.DiscoveryAndWaitForControlPlaneInitializedInput{
		Lister:  bootstrapClusterProxy.GetClient(),
		Cluster: cluster,
	}, util.GetInterval(e2eConfig, testName, "wait-controllers"))
	require.NoError(t, err)

	waitControlPlane := util.GetInterval(e2eConfig, testName, "wait-control-plane")
	require.NoError(t, util.WaitForControlPlaneToBeReady(ctx, bootstrapClusterProxy.GetClient(), controlPlane, waitControlPlane))

	workloadCluster := bootstrapClusterProxy.GetWorkloadCluster(ctx, cluster.Namespace, cluster.Name)
	probeCfg := workloadCluster.GetRESTConfig()
	probeCfg.Timeout = 2 * time.Second
	probeCfg.QPS = 50
	probeCfg.Burst = 50
	probeClient, err := kubernetes.NewForConfig(probeCfg)
	require.NoError(t, err)

	nodes := dockerEtcdNodes(cluster.Name)

	result := benchResult{Variant: variant, Started: time.Now()}
	result.ForceLeaderOnOldest = os.Getenv("BENCH_FORCE_LEADER_ON_OLDEST") == "true"
	result.LeaderInfoAvailable = etcdMembersReportLeader(ctx, probeClient)
	if !result.LeaderInfoAvailable {
		fmt.Println("BENCH: WARNING: no EtcdMember reports status.isLeader, the leader-aware selection cannot kick in")
	}

	for i := 1; i <= rollouts; i++ {
		fmt.Printf("BENCH: rollout %d/%d\n", i, rollouts)

		measureCtx, stopMeasure := context.WithCancel(ctx)
		etcdStats := make(chan etcdObservation, 1)
		probeStats := make(chan probeObservation, 1)
		go func() { etcdStats <- observeEtcdLeader(measureCtx, nodes) }()
		go func() { probeStats <- probeAPIServer(measureCtx, probeClient) }()

		forced := make(chan int, 1)
		if result.ForceLeaderOnOldest {
			toReplace, err := controlPlaneMachines(ctx, bootstrapClusterProxy.GetClient(), cluster)
			require.NoError(t, err)
			go func() {
				forced <- keepLeaderOnOldest(measureCtx, bootstrapClusterProxy.GetClient(), cluster, nodes, toReplace)
			}()
		} else {
			forced <- 0
		}

		start := time.Now()
		err := triggerControlPlaneRollout(ctx, bootstrapClusterProxy.GetClient(), controlPlane, i)
		if err == nil {
			err = waitForRolloutDone(ctx, bootstrapClusterProxy.GetClient(), cluster, controlPlane, waitControlPlane)
		}
		duration := time.Since(start)

		stopMeasure()
		e := <-etcdStats
		p := <-probeStats
		f := <-forced
		require.NoError(t, err, "rollout %d", i)

		termDelta := e.lastTerm - e.firstTerm
		elections := uint64(0)
		if termDelta > uint64(f) {
			elections = termDelta - uint64(f)
		}

		r := rolloutResult{
			Rollout:         i,
			DurationSeconds: duration.Seconds(),
			LeaderChanges:   e.leaderChanges,
			TermDelta:       termDelta,
			ForcedTransfers: f,
			Elections:       elections,
			NoLeaderSamples: e.noLeaderSamples,
			EtcdSamples:     e.samples,
			ProbeTotal:      p.total,
			ProbeErrors:     p.errors,
			ProbeP50Ms:      percentileMs(p.latencies, 0.50),
			ProbeP99Ms:      percentileMs(p.latencies, 0.99),
			ProbeMaxMs:      percentileMs(p.latencies, 1),
		}
		fmt.Printf("BENCH: %+v\n", r)
		result.Rollouts = append(result.Rollouts, r)
	}

	out := os.Getenv("BENCH_OUTPUT")
	if out == "" {
		out = filepath.Join(artifactFolder, "etcd-bench", fmt.Sprintf("%s-%d.json", variant, result.Started.Unix()))
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(out), 0o755))
	data, err := json.MarshalIndent(result, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(out, data, 0o644))
	fmt.Printf("BENCH: results written to %s\n", out)
}

// triggerControlPlaneRollout changes the controller bootstrap config, which makes every control
// plane machine outdated without touching the k0s version.
func triggerControlPlaneRollout(ctx context.Context, c client.Client, cp *cpv1beta1.K0sControlPlane, n int) error {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cpv1beta1.GroupVersion.WithKind("K0sControlPlane"))
	if err := c.Get(ctx, client.ObjectKeyFromObject(cp), u); err != nil {
		return err
	}
	cmds, _, err := unstructured.NestedStringSlice(u.Object, "spec", "k0sConfigSpec", "preStartCommands")
	if err != nil {
		return err
	}
	kept := cmds[:0]
	for _, cmd := range cmds {
		if !strings.HasPrefix(cmd, "echo bench-rollout-") {
			kept = append(kept, cmd)
		}
	}
	kept = append(kept, fmt.Sprintf("echo bench-rollout-%d", n))

	return patchK0sConfigSpec(ctx, c, cp, map[string]any{"preStartCommands": kept})
}

func patchK0sConfigSpec(ctx context.Context, c client.Client, cp *cpv1beta1.K0sControlPlane, fields map[string]any) error {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cpv1beta1.GroupVersion.WithKind("K0sControlPlane"))
	u.SetNamespace(cp.Namespace)
	u.SetName(cp.Name)

	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"k0sConfigSpec": fields}})
	if err != nil {
		return err
	}
	return c.Patch(ctx, u, client.RawPatch(types.MergePatchType, patch))
}

// withK0sDownloadURL sets downloadURL on the control plane and worker bootstrap configs of the
// cluster template, so workers do not run a k0s version too far from the control plane's.
func withK0sDownloadURL(template []byte, url string) ([]byte, error) {
	docs := strings.Split(string(template), "\n---\n")
	for i, doc := range docs {
		obj := map[string]any{}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			return nil, err
		}
		var fields []string
		switch obj["kind"] {
		case "K0sControlPlane":
			fields = []string{"spec", "k0sConfigSpec", "downloadURL"}
		case "K0sWorkerConfig":
			fields = []string{"spec", "downloadURL"}
		case "K0sWorkerConfigTemplate":
			fields = []string{"spec", "template", "spec", "downloadURL"}
		default:
			continue
		}
		if err := unstructured.SetNestedField(obj, url, fields...); err != nil {
			return nil, err
		}
		out, err := yaml.Marshal(obj)
		if err != nil {
			return nil, err
		}
		docs[i] = string(out)
	}
	return []byte(strings.Join(docs, "\n---\n")), nil
}

// etcdMembersReportLeader tells whether any EtcdMember in the workload cluster has status.isLeader set.
func etcdMembersReportLeader(ctx context.Context, c kubernetes.Interface) bool {
	raw, err := c.CoreV1().RESTClient().Get().AbsPath("/apis/etcd.k0sproject.io/v1beta1/etcdmembers").DoRaw(ctx)
	if err != nil {
		fmt.Printf("BENCH: listing EtcdMembers: %v\n", err)
		return false
	}
	var list struct {
		Items []struct {
			Status map[string]any `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		fmt.Printf("BENCH: decoding EtcdMembers: %v\n", err)
		return false
	}
	for _, m := range list.Items {
		if _, found := m.Status["isLeader"]; found {
			return true
		}
	}
	return false
}

// waitForRolloutDone waits for the controller to notice the change, then for every replica to be
// up to date and ready, and for the replaced machines (and so their etcd members) to be gone.
func waitForRolloutDone(ctx context.Context, c client.Client, cluster *clusterv1.Cluster, cp *cpv1beta1.K0sControlPlane, interval util.Interval) error {
	key := client.ObjectKeyFromObject(cp)
	current := &cpv1beta1.K0sControlPlane{}

	err := wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, key, current); err != nil {
			return false, nil
		}
		return current.Status.UpdatedReplicas < current.Spec.Replicas, nil
	})
	if err != nil {
		return fmt.Errorf("rollout did not start: %w", err)
	}

	if err := util.WaitForControlPlaneToBeReady(ctx, c, cp, interval); err != nil {
		return err
	}

	return wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		machines, err := controlPlaneMachines(ctx, c, cluster)
		if err != nil {
			return false, nil
		}
		return int32(len(machines)) == cp.Spec.Replicas, nil
	})
}

func controlPlaneMachines(ctx context.Context, c client.Client, cluster *clusterv1.Cluster) ([]clusterv1.Machine, error) {
	machines := &clusterv1.MachineList{}
	err := c.List(ctx, machines,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels{
			clusterv1.ClusterNameLabel:         cluster.Name,
			clusterv1.MachineControlPlaneLabel: "true",
		},
	)
	return machines.Items, err
}

// keepLeaderOnOldest moves the etcd leadership, every second if needed, to the oldest of the given
// machines that is not being deleted yet. It returns the number of leadership moves it made.
func keepLeaderOnOldest(ctx context.Context, c client.Client, cluster *clusterv1.Cluster, listNodes etcdNodes, toReplace []clusterv1.Machine) int {
	pending := map[types.UID]bool{}
	for _, m := range toReplace {
		pending[m.UID] = true
	}
	transfers := 0

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return transfers
		case <-ticker.C:
		}

		machines, err := controlPlaneMachines(ctx, c, cluster)
		if err != nil {
			continue
		}
		var target *clusterv1.Machine
		for i := range machines {
			m := &machines[i]
			if !pending[m.UID] || !m.DeletionTimestamp.IsZero() || !m.Status.NodeRef.IsDefined() {
				continue
			}
			if target == nil || m.CreationTimestamp.Before(&target.CreationTimestamp) {
				target = m
			}
		}
		if target == nil {
			continue
		}

		nodes, err := listNodes(ctx)
		if err != nil || len(nodes) == 0 {
			continue
		}
		members, leader, err := etcdMembers(ctx, nodes)
		if err != nil || leader == 0 {
			continue
		}
		targetID, ok := members[target.Status.NodeRef.Name]
		if !ok {
			fmt.Printf("BENCH: no etcd member named after node %s, members: %v\n", target.Status.NodeRef.Name, members)
			continue
		}
		if targetID == leader {
			continue
		}

		// MoveLeader is only served by the current leader.
		var leaderNode *etcdNode
		for name, id := range members {
			if id != leader {
				continue
			}
			for i := range nodes {
				if nodes[i].name == name {
					leaderNode = &nodes[i]
				}
			}
		}
		if leaderNode == nil {
			continue
		}

		body := fmt.Sprintf(`{"targetID":"%d"}`, targetID)
		if _, err := etcdRequest(ctx, *leaderNode, "/v3/maintenance/transfer-leadership", body); err != nil {
			fmt.Printf("BENCH: moving leadership to %s: %v\n", target.Name, err)
			continue
		}
		fmt.Printf("BENCH: moved leadership to %s\n", target.Name)
		transfers++
	}
}

type etcdObservation struct {
	samples         int
	noLeaderSamples int
	leaderChanges   int
	firstTerm       uint64
	lastTerm        uint64
}

// observeEtcdLeader samples the etcd status every second on the control plane nodes, so the
// measure goes neither through the apiserver nor through the controller under test.
func observeEtcdLeader(ctx context.Context, listNodes etcdNodes) etcdObservation {
	var (
		obs        etcdObservation
		lastLeader uint64
	)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		leader, term, err := etcdStatus(ctx, listNodes)
		if err == nil {
			obs.samples++
			if obs.firstTerm == 0 {
				obs.firstTerm = term
			}
			if term > obs.lastTerm {
				obs.lastTerm = term
			}
			switch {
			case leader == 0:
				obs.noLeaderSamples++
			case lastLeader != 0 && leader != lastLeader:
				obs.leaderChanges++
				lastLeader = leader
			default:
				lastLeader = leader
			}
		}

		select {
		case <-ctx.Done():
			return obs
		case <-ticker.C:
		}
	}
}

// etcdStatus asks the first control plane node that answers for its view of the leader.
func etcdStatus(ctx context.Context, listNodes etcdNodes) (leader uint64, term uint64, err error) {
	nodes, err := listNodes(ctx)
	if err != nil {
		return 0, 0, err
	}

	lastErr := errors.New("no control plane node found")
	for _, n := range nodes {
		raw, err := etcdRequest(ctx, n, "/v3/maintenance/status", "{}")
		if err != nil {
			lastErr = err
			continue
		}
		var status struct {
			Leader   string `json:"leader"`
			RaftTerm string `json:"raftTerm"`
		}
		if err := json.Unmarshal(raw, &status); err != nil {
			lastErr = err
			continue
		}
		leader, _ = strconv.ParseUint(status.Leader, 10, 64)
		term, _ = strconv.ParseUint(status.RaftTerm, 10, 64)
		return leader, term, nil
	}
	return 0, 0, lastErr
}

// etcdMembers returns the etcd member IDs by member name, and the current leader ID.
func etcdMembers(ctx context.Context, nodes []etcdNode) (map[string]uint64, uint64, error) {
	lastErr := errors.New("no control plane node found")
	for _, n := range nodes {
		raw, err := etcdRequest(ctx, n, "/v3/cluster/member/list", "{}")
		if err != nil {
			lastErr = err
			continue
		}
		var list struct {
			Members []struct {
				ID   string `json:"ID"`
				Name string `json:"name"`
			} `json:"members"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			lastErr = err
			continue
		}
		raw, err = etcdRequest(ctx, n, "/v3/maintenance/status", "{}")
		if err != nil {
			lastErr = err
			continue
		}
		var status struct {
			Leader string `json:"leader"`
		}
		if err := json.Unmarshal(raw, &status); err != nil {
			lastErr = err
			continue
		}

		members := make(map[string]uint64, len(list.Members))
		for _, m := range list.Members {
			id, _ := strconv.ParseUint(m.ID, 10, 64)
			members[m.Name] = id
		}
		leader, _ := strconv.ParseUint(status.Leader, 10, 64)
		return members, leader, nil
	}
	return nil, 0, lastErr
}

// etcdNode is a control plane node running an etcd member, and a way to run commands on it.
type etcdNode struct {
	// name is the node name, which k0s also uses as etcd member name.
	name string
	run  func(ctx context.Context, args ...string) ([]byte, error)
}

// etcdNodes lists the control plane nodes the test can currently reach.
type etcdNodes func(ctx context.Context) ([]etcdNode, error)

// dockerEtcdNodes reaches the CAPD node containers of the cluster with docker exec.
func dockerEtcdNodes(clusterName string) etcdNodes {
	var (
		mu        sync.Mutex
		hostnames = map[string]string{} // container -> hostname, which is the node name
	)
	return func(ctx context.Context) ([]etcdNode, error) {
		out, err := exec.CommandContext(ctx, "docker", "ps",
			"--filter", "label=io.x-k8s.kind.cluster="+clusterName,
			"--format", `{{.Names}} {{.Label "io.x-k8s.kind.role"}}`).Output()
		if err != nil {
			return nil, err
		}

		mu.Lock()
		defer mu.Unlock()
		var nodes []etcdNode
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || (len(fields) > 1 && fields[1] == "external-load-balancer") {
				continue
			}
			container := fields[0]
			if _, ok := hostnames[container]; !ok {
				h, err := exec.CommandContext(ctx, "docker", "exec", container, "hostname").Output()
				if err != nil {
					continue
				}
				hostnames[container] = strings.TrimSpace(string(h))
			}
			nodes = append(nodes, etcdNode{
				name: hostnames[container],
				run: func(ctx context.Context, args ...string) ([]byte, error) {
					return exec.CommandContext(ctx, "docker", append([]string{"exec", container}, args...)...).Output()
				},
			})
		}
		return nodes, nil
	}
}

// etcdRequest calls the etcd gRPC gateway of the member running on the given node.
func etcdRequest(ctx context.Context, node etcdNode, path, body string) ([]byte, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return node.run(cmdCtx,
		"curl", "-sf", "--max-time", "2",
		"--cacert", "/var/lib/k0s/pki/etcd/ca.crt",
		"--cert", "/var/lib/k0s/pki/apiserver-etcd-client.crt",
		"--key", "/var/lib/k0s/pki/apiserver-etcd-client.key",
		"-X", "POST", "-d", body,
		"https://127.0.0.1:2379"+path)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type probeObservation struct {
	total     int
	errors    int
	latencies []time.Duration
}

// probeAPIServer reads a ConfigMap every 200ms through the workload cluster load balancer. A GET
// without resourceVersion is a quorum read, so it fails or stalls while etcd has no leader.
func probeAPIServer(ctx context.Context, c kubernetes.Interface) probeObservation {
	var (
		obs probeObservation
		mu  sync.Mutex
		wg  sync.WaitGroup
	)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return obs
		case <-ticker.C:
		}
		// Probes run concurrently so a stalled request does not hide the following ones.
		wg.Add(1)
		go func() {
			defer wg.Done()
			reqCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			start := time.Now()
			_, err := c.CoreV1().ConfigMaps(metav1.NamespaceDefault).Get(reqCtx, "kube-root-ca.crt", metav1.GetOptions{})
			elapsed := time.Since(start)

			mu.Lock()
			defer mu.Unlock()
			obs.total++
			if err != nil {
				obs.errors++
				return
			}
			obs.latencies = append(obs.latencies, elapsed)
		}()
	}
}

func percentileMs(d []time.Duration, p float64) float64 {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	idx := int(p*float64(len(s))+0.5) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(s) {
		idx = len(s) - 1
	}
	return float64(s[idx].Microseconds()) / 1000
}
