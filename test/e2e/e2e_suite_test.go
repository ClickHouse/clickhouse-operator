package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/zapr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	uberzap "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/ClickHouse/clickhouse-operator/internal/app"
	ctrltestutil "github.com/ClickHouse/clickhouse-operator/internal/controller/testutil"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
	"github.com/ClickHouse/clickhouse-operator/internal/upgrade"
	"github.com/ClickHouse/clickhouse-operator/test/supported"
	"github.com/ClickHouse/clickhouse-operator/test/testutil"
)

const (
	pollingInterval = testutil.PollInterval

	managerStopTimeout = 30 * time.Second

	// operatorUser is impersonated by the manager so the cluster label policy matches only its requests.
	operatorUser = "clickhouse-operator"
)

var (
	BaseVersion   = testutil.BaseVersion.Version()
	UpdateVersion = testutil.UpdateVersion.Version()
)

var (
	sharding       testutil.ShardingConfig
	env            *testutil.Env
	k8sClient      client.Client
	config         *rest.Config
	podDialer      controllerutil.DialContextFunc
	invariants     *testutil.InvariantSet
	errorLogs      *observer.ObservedLogs
	defaultStorage = corev1.PersistentVolumeClaimSpec{
		AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("1Gi"),
			},
		},
	}
)

// Shared, cluster-scoped state is installed on Ginkgo process 1 only and torn down there after
// every process finishes; these handles carry it between the Synchronized setup/teardown nodes.
var (
	sharedClient  client.Client
	sharedObjects []client.Object
)

// Run e2e tests using the Ginkgo runner.
func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)

	if err := sharding.Load(); err != nil {
		t.Fatalf("failed to load sharding config: %v", err)
	}

	_, _ = fmt.Fprintln(GinkgoWriter, "Starting clickhouse-operator suite")

	RunSpecs(t, "e2e suite")
}

// Forbid Ordered containers at the suite level so the sharding contract holds.
var _ = ReportBeforeSuite(func(report Report) {
	var offenders []string
	for _, s := range report.SpecReports {
		if s.IsInOrderedContainer {
			offenders = append(offenders, fmt.Sprintf("  %s @ %s", s.FullText(), s.LeafNodeLocation))
		}
	}

	if len(offenders) > 0 {
		Fail("Ordered containers are not allowed (sharding-incompatible):\n" + strings.Join(offenders, "\n"))
	}
})

// Process 1 installs the shared, cluster-scoped state once; every process then starts its own
// manager scoped to the objects it creates (see SetupOptions.ScopeByProcess), so specs can run
// across parallel Ginkgo processes without the managers reconciling each other's clusters.
var _ = SynchronizedBeforeSuite(func(ctx context.Context) []byte {
	sharedClient = testutil.SetupEnv(testutil.SetupOptions{CertManagerScheme: true}).Client

	By("pre-loading clickhouse images into kind")

	imagePuller := testutil.PreloadImages(ctx, []string{
		"docker.io/clickhouse/clickhouse-server:" + BaseVersion,
		"docker.io/clickhouse/clickhouse-server:" + UpdateVersion,
		"docker.io/clickhouse/clickhouse-keeper:" + BaseVersion,
		"docker.io/clickhouse/clickhouse-keeper:" + UpdateVersion,
	})

	By("installing CRDs")
	Expect(testutil.InstallCRDs(ctx)).To(Succeed())

	By("installing the cert-manager")
	Expect(testutil.InstallCertManager(ctx)).To(Succeed())

	By("installing the NetworkPolicy controller")
	Expect(testutil.InstallNetworkPolicyController(ctx)).To(Succeed())

	By("installing the cluster label admission policy")

	sharedObjects = installClusterLabelPolicy(ctx, sharedClient)

	if err := imagePuller.Wait(); err != nil {
		GinkgoWriter.Printf("failed to pre pull images: %s", err)
	}

	return nil
}, func(_ []byte) {
	errorCore, observed := observer.New(zapcore.ErrorLevel)
	errorLogs = observed

	logger := zap.NewRaw(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true), zap.RawZapOpts(
		uberzap.WrapCore(func(core zapcore.Core) zapcore.Core { return zapcore.NewTee(core, errorCore) }),
	))
	zapLogger := controllerutil.NewLogger(logger)

	ctrl.SetLogger(zapr.NewLogger(logger))

	env = testutil.SetupEnv(testutil.SetupOptions{
		CertManagerScheme:       true,
		RequireExplicitImageTag: true,
		ScopeByProcess:          true,
	})
	k8sClient, config, podDialer = env.Client, env.Config, env.Dialer

	By("setting up the manager")

	settings := app.Settings{
		MetricsAddr:             "0",
		ProbeAddr:               "0",
		EnablePDB:               true,
		EnableNetworkPolicy:     true,
		EnableFilteredCache:     true,
		ResyncPeriod:            time.Minute,
		MaxConcurrentReconciles: 4,
		ObserveInterval:         15 * time.Second,
		VersionUpdateInterval:   time.Hour,
	}

	operatorConfig := rest.CopyConfig(config)
	operatorConfig.Impersonate = rest.ImpersonationConfig{UserName: operatorUser, Groups: []string{"system:masters"}}

	mgr, err := app.New(app.Components{
		RestConfig:         operatorConfig,
		Logger:             zapLogger,
		Dialer:             podDialer,
		Fetcher:            &upgrade.StaticFetcher{Releases: supported.Releases},
		CacheLabelSelector: env.CacheLabelSelector,
	}, settings)
	Expect(err).NotTo(HaveOccurred())

	mgrCtx, cancel := context.WithCancel(context.Background())
	mgrDone := make(chan struct{})

	go func() {
		defer close(mgrDone)
		defer GinkgoRecover()

		Expect(mgr.Start(mgrCtx)).To(Succeed())
	}()

	DeferCleanup(func() {
		cancel()

		select {
		case <-mgrDone:
		case <-time.After(managerStopTimeout):
			Fail("manager did not stop within " + managerStopTimeout.String())
		}

		ctrltestutil.AssertNoLeakedGoroutines()
	})

	// Registered after the leak assertion so the cache stops before it runs.
	DeferCleanup(env.StopCache)
})

// Per-process manager teardown is registered as DeferCleanup above; only the shared state
// installed on process 1 is torn down here, once every process has finished.
var _ = SynchronizedAfterSuite(func() {}, func(ctx context.Context) {
	for _, obj := range sharedObjects {
		Expect(client.IgnoreNotFound(sharedClient.Delete(ctx, obj))).To(Succeed())
	}

	By("removing CRDs")
	Expect(testutil.UninstallCRDs(ctx)).To(Succeed())
})

var _ = BeforeEach(func() {
	if !sharding.Enabled(CurrentSpecReport().FullText()) {
		Skip(fmt.Sprintf("not in shard %d/%d", sharding.Index, sharding.Total))
	}
})

var _ = BeforeEach(func() {
	invariants = testutil.StartInvariants(env, testutil.TestNamespace())
})

// Must precede the diagnostics hook: violations have to fail the spec before it checks Failed().
var _ = JustAfterEach(func() {
	if invariants != nil {
		invariants.StopAndCheck()
	}
})

var _ = JustAfterEach(func() {
	var entries []string

	for _, entry := range errorLogs.TakeAll() {
		text := fmt.Sprintf("%s %v", entry.Message, entry.ContextMap())

		// Teardown of earlier specs keeps logging errors for their terminating namespaces.
		if strings.Contains(text, "e2e-") && !strings.Contains(text, testutil.TestNamespace()) {
			continue
		}

		entries = append(entries, text)
	}

	Expect(entries).To(BeEmpty(), "operator logged errors")
})

var _ = JustAfterEach(func(ctx context.Context) {
	if !CurrentSpecReport().Failed() {
		return
	}

	testutil.DumpNamespaceDiagnostics(ctx, env, testutil.TestNamespace(), "report")
})

// installClusterLabelPolicy denies operator writes of objects and pod templates missing the
// cluster label. It returns the created objects so the caller can remove them once every
// parallel process has finished.
func installClusterLabelPolicy(ctx context.Context, cli client.Client) []client.Object {
	GinkgoHelper()

	rule := func(group string, resources ...string) admissionregistrationv1.NamedRuleWithOperations {
		return admissionregistrationv1.NamedRuleWithOperations{
			Operations:  []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
			APIGroups:   []string{group},
			APIVersions: []string{"*"},
			Resources:   resources,
		}
	}

	hasLabel := func(meta string) string {
		return fmt.Sprintf("has(%[1]s.labels) && %[2]q in %[1]s.labels", meta, controllerutil.LabelClusterKey)
	}

	policy := admissionregistrationv1.ValidatingAdmissionPolicy{
		Name: "operator-cluster-label",
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{rule("*", "*")},
				// Secrets and PVCs may be user-provided.
				ExcludeResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					rule("", "events", "secrets", "persistentvolumeclaims"),
					rule("events.k8s.io", "events"),
				},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "operator",
				Expression: fmt.Sprintf("request.userInfo.username == %q", operatorUser),
			}},
			Validations: []admissionregistrationv1.Validation{{
				Expression: hasLabel("object.metadata"),
				Message:    "missing " + controllerutil.LabelClusterKey + " label",
			}, {
				Expression: "!has(object.spec) || !has(object.spec.template) || " +
					"(has(object.spec.template.metadata) && " + hasLabel("object.spec.template.metadata") + ")",
				Message: "missing " + controllerutil.LabelClusterKey + " label in the pod template",
			}},
		},
	}

	binding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		Name: policy.Name,
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        policy.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}

	objects := []client.Object{&policy, &binding}
	for _, obj := range objects {
		Expect(client.IgnoreAlreadyExists(cli.Create(ctx, obj))).To(Succeed())
	}

	return objects
}
