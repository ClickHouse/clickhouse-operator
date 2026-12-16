package testutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

// ProcessLabelKey labels every test-created object with its Ginkgo process index so each
// parallel process runs a manager scoped to only its own objects. See SetupEnv.
const ProcessLabelKey = "e2e.clickhouse.com/parallel-process"

// SetupOptions configures the shared suite bootstrap.
type SetupOptions struct {
	// CertManagerScheme registers cert-manager types into the scheme.
	CertManagerScheme bool
	// RequireExplicitImageTag rejects cluster CR creation without an image tag.
	RequireExplicitImageTag bool
	// ScopeByProcess labels created objects with the Ginkgo process index and exposes a
	// matching CacheLabelSelector on Env, so a per-process manager only sees its own objects.
	// Used by the parallel e2e suite; leave false for suites that drive a cluster-wide operator.
	ScopeByProcess bool
}

// SetupEnv resolves kubeconfig, registers schemes and builds the suite Env.
func SetupEnv(opts SetupOptions) *Env {
	GinkgoHelper()

	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		kubeconfig = filepath.Join(homedir.HomeDir(), ".kube", "config")
	}

	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	Expect(err).NotTo(HaveOccurred())

	Expect(v1.AddToScheme(scheme.Scheme)).To(Succeed())
	// +kubebuilder:scaffold:scheme

	if opts.CertManagerScheme {
		Expect(certv1.AddToScheme(scheme.Scheme)).To(Succeed())
	}

	baseClient, err := client.NewWithWatch(config, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())

	// When scoping by process, tag every created object with this process's index; the suite
	// scopes that process's manager to the matching selector so parallel processes never
	// reconcile each other's clusters. GinkgoParallelProcess returns 1 for a serial run.
	var (
		processLabel map[string]string
		selector     labels.Selector
	)
	if opts.ScopeByProcess {
		processLabel = map[string]string{ProcessLabelKey: strconv.Itoa(GinkgoParallelProcess())}
		selector = labels.SelectorFromSet(processLabel)
	}

	cli := client.Client(baseClient)
	if opts.RequireExplicitImageTag || opts.ScopeByProcess {
		cli = interceptor.NewClient(baseClient, interceptor.Funcs{
			Create: createInterceptor(opts.RequireExplicitImageTag, processLabel),
		})
	}

	return &Env{
		Client:             cli,
		Config:             config,
		Dialer:             NewPortForwardDialer(config),
		CacheLabelSelector: selector,
	}
}

// createInterceptor stamps the per-process label on every created object (so the scoped
// manager can see it) and, for cluster CRs, into spec.labels so the operator propagates it
// onto all child objects. It optionally enforces an explicit image tag on cluster CRs.
func createInterceptor(
	requireImageTag bool, processLabel map[string]string,
) func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
	return func(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if processLabel != nil {
			obj.SetLabels(controllerutil.MergeMaps(obj.GetLabels(), processLabel))
		}

		switch cr := obj.(type) {
		case *v1.ClickHouseCluster:
			if requireImageTag && cr.Spec.ContainerTemplate.Image.Tag == "" {
				return fmt.Errorf("refusing to create ClickHouseCluster %q without an explicit image tag", cr.Name)
			}

			if processLabel != nil {
				cr.Spec.Labels = controllerutil.MergeMaps(cr.Spec.Labels, processLabel)
			}

		case *v1.KeeperCluster:
			if requireImageTag && cr.Spec.ContainerTemplate.Image.Tag == "" {
				return fmt.Errorf("refusing to create KeeperCluster %q without an explicit image tag", cr.Name)
			}

			if processLabel != nil {
				cr.Spec.Labels = controllerutil.MergeMaps(cr.Spec.Labels, processLabel)
			}
		}

		if err := cli.Create(ctx, obj, opts...); err != nil {
			return fmt.Errorf("create %T: %w", obj, err)
		}

		return nil
	}
}
