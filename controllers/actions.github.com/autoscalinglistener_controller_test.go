package actionsgithubcom

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	ghalistenerconfig "github.com/actions/actions-runner-controller/cmd/ghalistener/config"
	scalefake "github.com/actions/actions-runner-controller/controllers/actions.github.com/multiclient/fake"
	"github.com/actions/actions-runner-controller/controllers/actions.github.com/secretresolver"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
)

const (
	autoscalingListenerTestTimeout  = time.Second * 20
	autoscalingListenerTestInterval = time.Millisecond * 250
)

var _ = Describe("Test AutoScalingListener controller", func() {
	var ctx context.Context
	var mgr ctrl.Manager
	var autoscalingNS *corev1.Namespace
	var autoscalingRunnerSet *v1alpha1.AutoscalingRunnerSet
	var configSecret *corev1.Secret
	var autoscalingListener *v1alpha1.AutoscalingListener
	var resourceCache *ResourceCache

	BeforeEach(func() {
		ctx = context.Background()
		autoscalingNS, mgr = createNamespace(GinkgoT(), k8sClient)
		configSecret = createDefaultSecret(GinkgoT(), k8sClient, autoscalingNS.Name)

		secretResolver := secretresolver.New(
			mgr.GetClient(),
			scalefake.NewMultiClient(),
		)

		resourceCache = newTestResourceCache()
		rb := ResourceBuilder{
			ResourceCache:  resourceCache,
			SecretResolver: secretResolver,
		}

		controller := &AutoscalingListenerReconciler{
			Client:          mgr.GetClient(),
			Scheme:          mgr.GetScheme(),
			Log:             logf.Log,
			ResourceBuilder: rb,
		}
		err := controller.SetupWithManager(mgr)
		Expect(err).NotTo(HaveOccurred(), "failed to setup controller")

		min := 1
		max := 10
		autoscalingRunnerSet = &v1alpha1.AutoscalingRunnerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asrs",
				Namespace: autoscalingNS.Name,
			},
			Spec: v1alpha1.AutoscalingRunnerSetSpec{
				GitHubConfigUrl:    "https://github.com/owner/repo",
				GitHubConfigSecret: configSecret.Name,
				MaxRunners:         &max,
				MinRunners:         &min,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "runner",
								Image: "ghcr.io/actions/runner",
							},
						},
					},
				},
			},
		}

		err = k8sClient.Create(ctx, autoscalingRunnerSet)
		Expect(err).NotTo(HaveOccurred(), "failed to create AutoScalingRunnerSet")

		autoscalingListener = &v1alpha1.AutoscalingListener{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asl",
				Namespace: autoscalingNS.Name,
				Labels: map[string]string{
					"arc.test/listener-label": "initial",
				},
			},
			Spec: v1alpha1.AutoscalingListenerSpec{
				GitHubConfigURL:               "https://github.com/owner/repo",
				GitHubConfigSecret:            configSecret.Name,
				RunnerScaleSetID:              1,
				AutoscalingRunnerSetNamespace: autoscalingRunnerSet.Namespace,
				AutoscalingRunnerSetName:      autoscalingRunnerSet.Name,
				EphemeralRunnerSetName:        "test-ers",
				MaxRunners:                    10,
				MinRunners:                    1,
				Image:                         "ghcr.io/owner/repo",
				ServiceAccountMetadata: &v1alpha1.ResourceMeta{
					Annotations: map[string]string{
						"arc.test/service-account-annotation": "initial",
					},
				},
				RoleMetadata: &v1alpha1.ResourceMeta{
					Annotations: map[string]string{
						"arc.test/role-annotation": "initial",
					},
				},
				RoleBindingMetadata: &v1alpha1.ResourceMeta{
					Annotations: map[string]string{
						"arc.test/role-binding-annotation": "initial",
					},
				},
				ConfigSecretMetadata: &v1alpha1.ResourceMeta{
					Labels: map[string]string{
						"arc.test/config-secret-label": "initial",
					},
					Annotations: map[string]string{
						"arc.test/config-secret-annotation": "initial",
					},
				},
			},
		}

		err = k8sClient.Create(ctx, autoscalingListener)
		Expect(err).NotTo(HaveOccurred(), "failed to create AutoScalingListener")

		startManagers(GinkgoT(), mgr)
	})

	Context("When creating a new AutoScalingListener", func() {
		It("It should create/add all required resources for a new AutoScalingListener (finalizer, secret, service account, role, rolebinding, pod)", func() {
			config := new(corev1.Secret)
			Eventually(
				func() error {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: scaleSetListenerConfigName(autoscalingListener), Namespace: configSecret.Namespace}, config)
					if err != nil {
						return err
					}
					return nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(Succeed(), "Config secret should be created")

			// Check if finalizer is added
			created := new(v1alpha1.AutoscalingListener)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, created)
					if err != nil {
						return "", err
					}
					if len(created.Finalizers) == 0 {
						return "", nil
					}
					return created.Finalizers[0], nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListenerFinalizerName), "AutoScalingListener should have a finalizer")

			// Check if service account is created
			serviceAccount := new(corev1.ServiceAccount)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, serviceAccount)
					if err != nil {
						return "", err
					}
					return serviceAccount.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListener.Name), "Service account should be created")

			// Check if role is created
			role := new(rbacv1.Role)
			Eventually(
				func() ([]rbacv1.PolicyRule, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Spec.AutoscalingRunnerSetNamespace}, role)
					if err != nil {
						return nil, err
					}

					return role.Rules, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(rulesForListenerRole([]string{autoscalingListener.Spec.EphemeralRunnerSetName})), "Role should be created")

			// Check if rolebinding is created
			roleBinding := new(rbacv1.RoleBinding)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Spec.AutoscalingRunnerSetNamespace}, roleBinding)
					if err != nil {
						return "", err
					}

					return roleBinding.RoleRef.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListener.Name), "Rolebinding should be created")

			// Check if pod is created
			pod := new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return pod.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListener.Name), "Pod should be created")

			Eventually(
				func() bool {
					return resourceCacheStateHasMainObjectEntries(resourceCache.listenerServiceAccount, created) &&
						resourceCacheStateHasMainObjectEntries(resourceCache.listenerRole, created) &&
						resourceCacheStateHasMainObjectEntries(resourceCache.listenerRoleBinding, created) &&
						resourceCacheStateHasMainObjectEntries(resourceCache.listenerPod, created)
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeTrue(), "AutoScalingListener service account, role, role binding, and pod resources should be cached after reconciliation")
		})
	})

	Context("When deleting a new AutoScalingListener", func() {
		It("It should cleanup all resources for a deleting AutoScalingListener before removing it", func() {
			// Waiting for the pod to be created
			pod := new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return pod.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListener.Name), "Pod should be created")

			created := new(v1alpha1.AutoscalingListener)
			err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, created)
			Expect(err).NotTo(HaveOccurred(), "failed to get AutoScalingListener")
			Eventually(
				func() bool {
					return resourceCacheStateHasMainObjectEntries(resourceCache.listenerServiceAccount, created) &&
						resourceCacheStateHasMainObjectEntries(resourceCache.listenerRole, created) &&
						resourceCacheStateHasMainObjectEntries(resourceCache.listenerRoleBinding, created) &&
						resourceCacheStateHasMainObjectEntries(resourceCache.listenerPod, created)
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeTrue(), "AutoScalingListener service account, role, role binding, and pod resources should be cached before deletion")

			// Delete the AutoScalingListener
			err = k8sClient.Delete(ctx, autoscalingListener)
			Expect(err).NotTo(HaveOccurred(), "failed to delete test AutoScalingListener")

			// Cleanup the listener pod
			Eventually(
				func() error {
					podList := new(corev1.PodList)
					err := k8sClient.List(ctx, podList, client.InNamespace(autoscalingListener.Namespace), client.MatchingFields{resourceOwnerKey: autoscalingListener.Name})
					if err != nil {
						return err
					}

					if len(podList.Items) > 0 {
						return fmt.Errorf("pod still exists")
					}

					return nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).ShouldNot(Succeed(), "failed to delete pod")

			// Cleanup the listener role binding
			Eventually(
				func() bool {
					roleBinding := new(rbacv1.RoleBinding)
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Spec.AutoscalingRunnerSetNamespace}, roleBinding)
					return kerrors.IsNotFound(err)
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeTrue(), "failed to delete role binding")

			// Cleanup the listener role
			Eventually(
				func() bool {
					role := new(rbacv1.Role)
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Spec.AutoscalingRunnerSetNamespace}, role)
					return kerrors.IsNotFound(err)
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeTrue(), "failed to delete role")

			// Cleanup the listener config
			Eventually(
				func() bool {
					config := new(corev1.Secret)
					err := k8sClient.Get(ctx, client.ObjectKey{Name: scaleSetListenerConfigName(autoscalingListener), Namespace: autoscalingListener.Namespace}, config)
					return kerrors.IsNotFound(err)
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeTrue(), "failed to delete config secret")

			// Cleanup the listener service account
			Eventually(
				func() error {
					serviceAccountList := new(corev1.ServiceAccountList)
					err := k8sClient.List(ctx, serviceAccountList, client.InNamespace(autoscalingListener.Namespace), client.MatchingFields{resourceOwnerKey: autoscalingListener.Name})
					if err != nil {
						return err
					}

					if len(serviceAccountList.Items) > 0 {
						return fmt.Errorf("service account still exists")
					}

					return nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).ShouldNot(Succeed(), "failed to delete service account")

			// The AutoScalingListener should be deleted
			Eventually(
				func() error {
					listenerList := new(v1alpha1.AutoscalingListenerList)
					err := k8sClient.List(ctx, listenerList, client.InNamespace(autoscalingListener.Namespace), client.MatchingFields{".metadata.name": autoscalingListener.Name})
					if err != nil {
						return err
					}

					if len(listenerList.Items) > 0 {
						return fmt.Errorf("AutoScalingListener still exists")
					}
					return nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).ShouldNot(Succeed(), "failed to delete AutoScalingListener")

			Eventually(
				func() bool {
					return resourceCacheStateHasMainObjectEntries(resourceCache.listenerServiceAccount, created) ||
						resourceCacheStateHasMainObjectEntries(resourceCache.listenerRole, created) ||
						resourceCacheStateHasMainObjectEntries(resourceCache.listenerRoleBinding, created) ||
						resourceCacheStateHasMainObjectEntries(resourceCache.listenerPod, created)
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeFalse(), "AutoScalingListener service account, role, role binding, and pod resources should be removed from cache after deletion")
		})
	})

	Context("React to changes in the AutoScalingListener", func() {
		It("It should update role to match EphemeralRunnerSet", func() {
			// Waiting for the pod is created
			pod := new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return pod.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListener.Name), "Pod should be created")

			// Update the AutoScalingListener
			updated := autoscalingListener.DeepCopy()
			updated.Spec.EphemeralRunnerSetName = "test-ers-updated"
			err := k8sClient.Patch(ctx, updated, client.MergeFrom(autoscalingListener))
			Expect(err).NotTo(HaveOccurred(), "failed to update test AutoScalingListener")

			// Check if role is updated with right rules
			role := new(rbacv1.Role)
			Eventually(
				func() ([]rbacv1.PolicyRule, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Spec.AutoscalingRunnerSetNamespace}, role)
					if err != nil {
						return nil, err
					}

					return role.Rules, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(rulesForListenerRole([]string{updated.Spec.EphemeralRunnerSetName})), "Role should be updated")
		})

		It("updates listener scaler configuration and recreates the listener pod", func() {
			pod := new(corev1.Pod)
			Eventually(
				func() error {
					return k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(Succeed(), "Listener pod should be created")
			oldPodUID := pod.UID

			current := new(v1alpha1.AutoscalingListener)
			err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, current)
			Expect(err).NotTo(HaveOccurred(), "failed to get AutoScalingListener")

			qps := 75
			burst := 150
			updated := current.DeepCopy()
			updated.Spec.ListenerConfig = &v1alpha1.ListenerConfig{
				Scaler: &v1alpha1.ScalerConfig{
					QPS:   &qps,
					Burst: &burst,
				},
			}
			err = k8sClient.Patch(ctx, updated, client.MergeFrom(current))
			Expect(err).NotTo(HaveOccurred(), "failed to update listener scaler configuration")

			secret := new(corev1.Secret)
			Eventually(
				func(g Gomega) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: scaleSetListenerConfigName(autoscalingListener), Namespace: autoscalingListener.Namespace}, secret)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get listener config Secret")

					var config ghalistenerconfig.Config
					err = json.Unmarshal(secret.Data["config.json"], &config)
					g.Expect(err).NotTo(HaveOccurred(), "failed to parse listener configuration file")
					g.Expect(config.ListenerConfig.GetScaler()).NotTo(BeNil())
					g.Expect(config.ListenerConfig.GetScaler().QPS).NotTo(BeNil())
					g.Expect(config.ListenerConfig.GetScaler().Burst).NotTo(BeNil())
					g.Expect(*config.ListenerConfig.GetScaler().QPS).To(Equal(qps))
					g.Expect(*config.ListenerConfig.GetScaler().Burst).To(Equal(burst))
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(Succeed(), "Listener config Secret should be updated")

			Eventually(
				func() (types.UID, error) {
					pod := new(corev1.Pod)
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					return pod.UID, err
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).ShouldNot(Equal(oldPodUID), "Listener pod should be recreated with the updated configuration")
		})

		It("propagates updated listener metadata to owned resources", func() {
			assertPropagatedMetadata := func(expected string) {
				Eventually(
					func(g Gomega) {
						serviceAccount := new(corev1.ServiceAccount)
						err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, serviceAccount)
						g.Expect(err).NotTo(HaveOccurred(), "failed to get ServiceAccount")
						g.Expect(serviceAccount.Labels["arc.test/listener-label"]).To(Equal(expected))
						g.Expect(serviceAccount.Annotations["arc.test/service-account-annotation"]).To(Equal(expected))
						if expected == "updated" {
							g.Expect(serviceAccount.Annotations["arc.test/new-service-account-annotation"]).To(Equal("added"))
						}

						role := new(rbacv1.Role)
						err = k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Spec.AutoscalingRunnerSetNamespace}, role)
						g.Expect(err).NotTo(HaveOccurred(), "failed to get Role")
						g.Expect(role.Labels["arc.test/listener-label"]).To(Equal(expected))
						g.Expect(role.Annotations["arc.test/role-annotation"]).To(Equal(expected))
						if expected == "updated" {
							g.Expect(role.Annotations["arc.test/new-role-annotation"]).To(Equal("added"))
						}

						roleBinding := new(rbacv1.RoleBinding)
						err = k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Spec.AutoscalingRunnerSetNamespace}, roleBinding)
						g.Expect(err).NotTo(HaveOccurred(), "failed to get RoleBinding")
						g.Expect(roleBinding.Labels["arc.test/listener-label"]).To(Equal(expected))
						g.Expect(roleBinding.Annotations["arc.test/role-binding-annotation"]).To(Equal(expected))
						if expected == "updated" {
							g.Expect(roleBinding.Annotations["arc.test/new-role-binding-annotation"]).To(Equal("added"))
						}

						secret := new(corev1.Secret)
						err = k8sClient.Get(ctx, client.ObjectKey{Name: scaleSetListenerConfigName(autoscalingListener), Namespace: autoscalingListener.Namespace}, secret)
						g.Expect(err).NotTo(HaveOccurred(), "failed to get config Secret")
						g.Expect(secret.Labels["arc.test/config-secret-label"]).To(Equal(expected))
						g.Expect(secret.Annotations["arc.test/config-secret-annotation"]).To(Equal(expected))
						if expected == "updated" {
							g.Expect(secret.Annotations["arc.test/new-config-secret-annotation"]).To(Equal("added"))
						}

						pod := new(corev1.Pod)
						err = k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
						g.Expect(err).NotTo(HaveOccurred(), "failed to get Pod")
						g.Expect(pod.Labels["arc.test/listener-label"]).To(Equal(expected))
					},
					autoscalingListenerTestTimeout,
					autoscalingListenerTestInterval,
				).Should(Succeed())
			}

			assertPropagatedMetadata("initial")

			current := new(v1alpha1.AutoscalingListener)
			err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, current)
			Expect(err).NotTo(HaveOccurred(), "failed to get AutoScalingListener")

			updated := current.DeepCopy()
			updated.Labels = map[string]string{
				"arc.test/listener-label": "updated",
			}
			updated.Spec.ServiceAccountMetadata = &v1alpha1.ResourceMeta{
				Annotations: map[string]string{
					"arc.test/service-account-annotation":     "updated",
					"arc.test/new-service-account-annotation": "added",
				},
			}
			updated.Spec.RoleMetadata = &v1alpha1.ResourceMeta{
				Annotations: map[string]string{
					"arc.test/role-annotation":     "updated",
					"arc.test/new-role-annotation": "added",
				},
			}
			updated.Spec.RoleBindingMetadata = &v1alpha1.ResourceMeta{
				Annotations: map[string]string{
					"arc.test/role-binding-annotation":     "updated",
					"arc.test/new-role-binding-annotation": "added",
				},
			}
			updated.Spec.ConfigSecretMetadata = &v1alpha1.ResourceMeta{
				Labels: map[string]string{
					"arc.test/config-secret-label": "updated",
				},
				Annotations: map[string]string{
					"arc.test/config-secret-annotation":     "updated",
					"arc.test/new-config-secret-annotation": "added",
				},
			}
			err = k8sClient.Patch(ctx, updated, client.MergeFrom(current))
			Expect(err).NotTo(HaveOccurred(), "failed to patch AutoScalingListener metadata")

			assertPropagatedMetadata("updated")
		})

		It("It should re-create pod but persist config secret whenever listener container is terminated", func() {
			// Waiting for the pod is created
			pod := new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return pod.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListener.Name), "Pod should be created")

			secret := new(corev1.Secret)
			Eventually(
				func() error {
					return k8sClient.Get(ctx, client.ObjectKey{Name: scaleSetListenerConfigName(autoscalingListener), Namespace: autoscalingListener.Namespace}, secret)
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(Succeed(), "Config secret should be created")

			oldPodUID := string(pod.UID)
			oldSecretUID := string(secret.UID)

			updated := pod.DeepCopy()
			updated.Status.ContainerStatuses = []corev1.ContainerStatus{
				{
					Name: autoscalingListenerContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 0,
						},
					},
				},
			}
			err := k8sClient.Status().Update(ctx, updated)
			Expect(err).NotTo(HaveOccurred(), "failed to update test pod")

			// Waiting for the new pod is created
			Eventually(
				func() (string, error) {
					pod := new(corev1.Pod)
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return string(pod.UID), nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).ShouldNot(BeEquivalentTo(oldPodUID), "Pod should be re-created")

			// Check if config secret persists (not re-created) to avoid race condition
			Eventually(
				func() (string, error) {
					secret := new(corev1.Secret)
					err := k8sClient.Get(ctx, client.ObjectKey{Name: scaleSetListenerConfigName(autoscalingListener), Namespace: autoscalingListener.Namespace}, secret)
					if err != nil {
						return "", err
					}

					return string(secret.UID), nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(oldSecretUID), "Config secret should persist (not be re-created)")
		})
	})

	Context("When the listener is stopped", func() {
		listenerKey := func() client.ObjectKey {
			return client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}
		}

		// The child resources are the listener's whole footprint: the pod that
		// acquires jobs, the config secret holding its credentials, and the RBAC
		// it runs under.
		//
		// A pod counts as removed once its deletion has been requested. envtest
		// runs no kubelet, so nothing confirms the delete and the pod lingers
		// Terminating for its whole 60s grace period; the controller has already
		// done everything it can at that point.
		expectChildResources := func(exist bool) {
			GinkgoHelper()

			Eventually(
				func(g Gomega) {
					pod := new(corev1.Pod)
					err := k8sClient.Get(ctx, listenerKey(), pod)
					if exist {
						g.Expect(err).NotTo(HaveOccurred(), "pod should exist")
						g.Expect(pod.DeletionTimestamp).To(BeNil(), "pod should not be terminating")
					} else {
						g.Expect(kerrors.IsNotFound(err) || (err == nil && pod.DeletionTimestamp != nil)).
							To(BeTrue(), "pod should be removed while the listener is stopped")
					}

					for _, resource := range []struct {
						name   string
						key    client.ObjectKey
						object client.Object
					}{
						{"config secret", client.ObjectKey{Name: scaleSetListenerConfigName(autoscalingListener), Namespace: autoscalingListener.Namespace}, new(corev1.Secret)},
						{"service account", listenerKey(), new(corev1.ServiceAccount)},
						{"role", client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Spec.AutoscalingRunnerSetNamespace}, new(rbacv1.Role)},
						{"role binding", client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Spec.AutoscalingRunnerSetNamespace}, new(rbacv1.RoleBinding)},
					} {
						err := k8sClient.Get(ctx, resource.key, resource.object)
						if exist {
							g.Expect(err).NotTo(HaveOccurred(), "%s should exist", resource.name)
							continue
						}
						g.Expect(kerrors.IsNotFound(err)).To(BeTrue(), "%s should be removed while the listener is stopped", resource.name)
					}
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(Succeed())
		}

		patchPhase := func(phase v1alpha1.AutoscalingListenerPhase) {
			GinkgoHelper()

			listener := new(v1alpha1.AutoscalingListener)
			Expect(k8sClient.Get(ctx, listenerKey(), listener)).To(Succeed())
			original := listener.DeepCopy()
			listener.Spec.Phase = phase
			Expect(k8sClient.Patch(ctx, listener, client.MergeFrom(original))).To(Succeed(), "failed to patch the listener phase")
		}

		It("removes the child resources but keeps the listener, and rebuilds them when started again", func() {
			expectChildResources(true)

			patchPhase(v1alpha1.AutoscalingListenerPhaseStopped)

			expectChildResources(false)

			// The listener itself is the record of a scale set that is meant to
			// come back, so it survives with its finalizer and spec intact.
			Consistently(
				func(g Gomega) {
					listener := new(v1alpha1.AutoscalingListener)
					g.Expect(k8sClient.Get(ctx, listenerKey(), listener)).To(Succeed())
					g.Expect(listener.DeletionTimestamp).To(BeNil(), "a stopped listener must not be deleted")
					g.Expect(listener.Finalizers).To(ContainElement(autoscalingListenerFinalizerName))
					g.Expect(listener.Spec.Phase).To(Equal(v1alpha1.AutoscalingListenerPhaseStopped))
				},
				2*time.Second,
				autoscalingListenerTestInterval,
			).Should(Succeed())

			patchPhase(v1alpha1.AutoscalingListenerPhaseRunning)

			expectChildResources(true)
		})
	})
})

var _ = Describe("Test AutoScalingListener customization", func() {
	var ctx context.Context
	var mgr ctrl.Manager
	var autoscalingNS *corev1.Namespace
	var autoscalingRunnerSet *v1alpha1.AutoscalingRunnerSet
	var configSecret *corev1.Secret
	var autoscalingListener *v1alpha1.AutoscalingListener

	var runAsUser int64 = 1001
	const sidecarContainerName = "sidecar"

	listenerPodTemplate := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:            autoscalingListenerContainerName,
					ImagePullPolicy: corev1.PullAlways,
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: &runAsUser,
					},
				},
				{
					Name:            sidecarContainerName,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Image:           "busybox",
				},
			},
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser: &runAsUser,
			},
		},
	}

	BeforeEach(func() {
		ctx = context.Background()
		autoscalingNS, mgr = createNamespace(GinkgoT(), k8sClient)
		configSecret = createDefaultSecret(GinkgoT(), k8sClient, autoscalingNS.Name)

		secretResolver := secretresolver.New(mgr.GetClient(), scalefake.NewMultiClient())

		rb := ResourceBuilder{
			ResourceCache:  newTestResourceCache(),
			SecretResolver: secretResolver,
		}

		controller := &AutoscalingListenerReconciler{
			Client:          mgr.GetClient(),
			Scheme:          mgr.GetScheme(),
			Log:             logf.Log,
			ResourceBuilder: rb,
		}
		err := controller.SetupWithManager(mgr)
		Expect(err).NotTo(HaveOccurred(), "failed to setup controller")

		min := 1
		max := 10
		autoscalingRunnerSet = &v1alpha1.AutoscalingRunnerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asrs",
				Namespace: autoscalingNS.Name,
			},
			Spec: v1alpha1.AutoscalingRunnerSetSpec{
				GitHubConfigUrl:    "https://github.com/owner/repo",
				GitHubConfigSecret: configSecret.Name,
				MaxRunners:         &max,
				MinRunners:         &min,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "runner",
								Image: "ghcr.io/actions/runner",
							},
						},
					},
				},
			},
		}

		err = k8sClient.Create(ctx, autoscalingRunnerSet)
		Expect(err).NotTo(HaveOccurred(), "failed to create AutoScalingRunnerSet")

		autoscalingListener = &v1alpha1.AutoscalingListener{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asltest",
				Namespace: autoscalingNS.Name,
			},
			Spec: v1alpha1.AutoscalingListenerSpec{
				GitHubConfigURL:               "https://github.com/owner/repo",
				GitHubConfigSecret:            configSecret.Name,
				RunnerScaleSetID:              1,
				AutoscalingRunnerSetNamespace: autoscalingRunnerSet.Namespace,
				AutoscalingRunnerSetName:      autoscalingRunnerSet.Name,
				EphemeralRunnerSetName:        "test-ers",
				MaxRunners:                    10,
				MinRunners:                    1,
				Image:                         "ghcr.io/owner/repo",
				Template:                      &listenerPodTemplate,
			},
		}

		err = k8sClient.Create(ctx, autoscalingListener)
		Expect(err).NotTo(HaveOccurred(), "failed to create AutoScalingListener")

		startManagers(GinkgoT(), mgr)
	})

	Context("When creating a new AutoScalingListener", func() {
		It("It should create customized pod with applied configuration", func() {
			// Check if finalizer is added
			created := new(v1alpha1.AutoscalingListener)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, created)
					if err != nil {
						return "", err
					}
					if len(created.Finalizers) == 0 {
						return "", nil
					}
					return created.Finalizers[0], nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListenerFinalizerName), "AutoScalingListener should have a finalizer")

			// Check if config is created
			config := new(corev1.Secret)
			Eventually(
				func() error {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: scaleSetListenerConfigName(autoscalingListener), Namespace: autoscalingListener.Namespace}, config)
					return err
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(Succeed(), "Config secret should be created")

			// Check if pod is created
			pod := new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return pod.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListener.Name), "Pod should be created")

			Expect(pod.Spec.SecurityContext.RunAsUser).To(Equal(&runAsUser), "Pod should have the correct security context")

			Expect(pod.Spec.Containers[0].Name).To(Equal(autoscalingListenerContainerName), "Pod should have the correct container name")
			Expect(pod.Spec.Containers[0].SecurityContext.RunAsUser).To(Equal(&runAsUser), "Pod should have the correct security context")
			Expect(pod.Spec.Containers[0].ImagePullPolicy).To(Equal(corev1.PullAlways), "Pod should have the correct image pull policy")

			Expect(pod.Spec.Containers[1].Name).To(Equal(sidecarContainerName), "Pod should have the correct container name")
			Expect(pod.Spec.Containers[1].Image).To(Equal("busybox"), "Pod should have the correct image")
			Expect(pod.Spec.Containers[1].ImagePullPolicy).To(Equal(corev1.PullIfNotPresent), "Pod should have the correct image pull policy")
		})
	})

	Context("When AutoscalingListener pod has interuptions", func() {
		It("Should re-create pod when it is deleted", func() {
			pod := new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return pod.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListener.Name), "Pod should be created")

			Expect(len(pod.Spec.Containers)).To(Equal(2), "Pod should have 2 containers")
			oldPodUID := string(pod.UID)

			err := k8sClient.Delete(ctx, pod)
			Expect(err).NotTo(HaveOccurred(), "failed to delete pod")

			pod = new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return string(pod.UID), nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).ShouldNot(BeEquivalentTo(oldPodUID), "Pod should be created")
		})

		It("Should re-create pod when the listener pod is terminated", func() {
			pod := new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return pod.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListener.Name), "Pod should be created")

			updated := pod.DeepCopy()
			oldPodUID := string(pod.UID)
			updated.Status.ContainerStatuses = []corev1.ContainerStatus{
				{
					Name: autoscalingListenerContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 1,
						},
					},
				},
				{
					Name: sidecarContainerName,
					State: corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{},
					},
				},
			}
			err := k8sClient.Status().Update(ctx, updated)
			Expect(err).NotTo(HaveOccurred(), "failed to update pod status")

			pod = new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return string(pod.UID), nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).ShouldNot(BeEquivalentTo(oldPodUID), "Pod should be created")
		})

		It("Should delete the listener when the listener reports its runner scale set is gone", func() {
			pod := new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return pod.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeEquivalentTo(autoscalingListener.Name), "Pod should be created")

			updated := pod.DeepCopy()
			updated.Status.ContainerStatuses = []corev1.ContainerStatus{
				{
					Name: autoscalingListenerContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: ghalistenerconfig.ExitCodeRunnerScaleSetNotFound,
						},
					},
				},
				{
					Name: sidecarContainerName,
					State: corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{},
					},
				},
			}
			err := k8sClient.Status().Update(ctx, updated)
			Expect(err).NotTo(HaveOccurred(), "failed to update pod status")

			// A new pod would carry the same dead scale set ID, so the listener
			// itself has to go for the AutoscalingRunnerSet controller to
			// rebuild it.
			Eventually(
				func() bool {
					err := k8sClient.Get(ctx, client.ObjectKeyFromObject(autoscalingListener), new(v1alpha1.AutoscalingListener))
					return kerrors.IsNotFound(err)
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(BeTrue(), "AutoscalingListener should be deleted")
		})

		It("Should re-create pod when the listener pod is evicted", func() {
			pod := new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(
						ctx,
						client.ObjectKey{
							Name:      autoscalingListener.Name,
							Namespace: autoscalingListener.Namespace,
						},
						pod,
					)
					if err != nil {
						return "", err
					}

					return pod.Name, nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).Should(
				BeEquivalentTo(autoscalingListener.Name),
				"Pod should be created",
			)

			updated := pod.DeepCopy()
			oldPodUID := string(pod.UID)
			updated.Status.Reason = "Evicted"
			err := k8sClient.Status().Update(ctx, updated)
			Expect(err).NotTo(HaveOccurred(), "failed to update pod status")

			pod = new(corev1.Pod)
			Eventually(
				func() (string, error) {
					err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
					if err != nil {
						return "", err
					}

					return string(pod.UID), nil
				},
				autoscalingListenerTestTimeout,
				autoscalingListenerTestInterval,
			).ShouldNot(
				BeEquivalentTo(oldPodUID),
				"Pod should be created",
			)
		})
	})
})

var _ = Describe("AutoscalingListener dead pod recovery", func() {
	var (
		ctx                   context.Context
		mgr                   ctrl.Manager
		autoscalingNS         *corev1.Namespace
		autoscalingRunnerSet  *v1alpha1.AutoscalingRunnerSet
		autoscalingListener   *v1alpha1.AutoscalingListener
		configSecret          *corev1.Secret
		reconcileRequest      ctrl.Request
		newListenerReconciler func(client.Client) *AutoscalingListenerReconciler
	)

	BeforeEach(func() {
		ctx = context.Background()
		autoscalingNS, mgr = createNamespace(GinkgoT(), k8sClient)
		configSecret = createDefaultSecret(GinkgoT(), k8sClient, autoscalingNS.Name)

		min := 1
		max := 10
		autoscalingRunnerSet = &v1alpha1.AutoscalingRunnerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asrs",
				Namespace: autoscalingNS.Name,
			},
			Spec: v1alpha1.AutoscalingRunnerSetSpec{
				GitHubConfigUrl:    "https://github.com/owner/repo",
				GitHubConfigSecret: configSecret.Name,
				MaxRunners:         &max,
				MinRunners:         &min,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "runner",
								Image: "ghcr.io/actions/runner",
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, autoscalingRunnerSet)).To(Succeed())

		autoscalingListener = &v1alpha1.AutoscalingListener{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asl",
				Namespace: autoscalingNS.Name,
				Labels: map[string]string{
					"arc.test/listener-label": "desired",
				},
			},
			Spec: v1alpha1.AutoscalingListenerSpec{
				GitHubConfigURL:               "https://github.com/owner/repo",
				GitHubConfigSecret:            configSecret.Name,
				RunnerScaleSetID:              1,
				AutoscalingRunnerSetNamespace: autoscalingRunnerSet.Namespace,
				AutoscalingRunnerSetName:      autoscalingRunnerSet.Name,
				EphemeralRunnerSetName:        "test-ers",
				MaxRunners:                    10,
				MinRunners:                    1,
				Image:                         "ghcr.io/owner/repo",
			},
		}
		Expect(k8sClient.Create(ctx, autoscalingListener)).To(Succeed())

		reconcileRequest = ctrl.Request{NamespacedName: client.ObjectKeyFromObject(autoscalingListener)}
		newListenerReconciler = func(c client.Client) *AutoscalingListenerReconciler {
			return &AutoscalingListenerReconciler{
				Client: c,
				Scheme: mgr.GetScheme(),
				Log:    logf.Log,
				ResourceBuilder: ResourceBuilder{
					ResourceCache:  newTestResourceCache(),
					SecretResolver: secretresolver.New(c, scalefake.NewMultiClient()),
					Scheme:         mgr.GetScheme(),
				},
			}
		}
	})

	waitForListenerPod := func(reconciler *AutoscalingListenerReconciler) *corev1.Pod {
		Eventually(
			func() error {
				_, err := reconciler.Reconcile(ctx, reconcileRequest)
				if err != nil {
					return err
				}

				return k8sClient.Get(ctx, reconcileRequest.NamespacedName, new(corev1.Pod))
			},
			autoscalingListenerTestTimeout,
			autoscalingListenerTestInterval,
		).Should(Succeed())

		pod := new(corev1.Pod)
		Expect(k8sClient.Get(ctx, reconcileRequest.NamespacedName, pod)).To(Succeed())
		return pod
	}

	markPodDeadWithMetadataDrift := func(pod *corev1.Pod, evicted bool) {
		original := pod.DeepCopy()
		pod.Labels["arc.test/listener-label"] = "stale"
		pod.Annotations[AnnotationKeyListenerConfigResourceVersion] = "stale"
		Expect(k8sClient.Patch(ctx, pod, client.MergeFrom(original))).To(Succeed())

		Expect(k8sClient.Get(ctx, reconcileRequest.NamespacedName, pod)).To(Succeed())
		if evicted {
			pod.Status.Reason = "Evicted"
		} else {
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{
				{
					Name: autoscalingListenerContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{ExitCode: 1},
					},
				},
			}
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	recoverDeadPod := func(evicted, forbidPodPatch bool) {
		bootstrapReconciler := newListenerReconciler(k8sClient)
		pod := waitForListenerPod(bootstrapReconciler)
		oldPodUID := pod.UID
		markPodDeadWithMetadataDrift(pod, evicted)

		reconcilerClient := client.Client(k8sClient)
		var podPatchAttempts atomic.Int32
		if forbidPodPatch {
			watchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: mgr.GetScheme()})
			Expect(err).NotTo(HaveOccurred())
			reconcilerClient = interceptor.NewClient(watchClient, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						podPatchAttempts.Add(1)
						return kerrors.NewForbidden(schema.GroupResource{Resource: "pods"}, obj.GetName(), fmt.Errorf("pod patches are forbidden"))
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
		}

		reconciler := newListenerReconciler(reconcilerClient)
		_, err := reconciler.Reconcile(ctx, reconcileRequest)
		Expect(err).NotTo(HaveOccurred())
		Expect(podPatchAttempts.Load()).To(BeZero(), "dead listener pods must be deleted before metadata is patched")

		Eventually(
			func() error {
				_, err := reconciler.Reconcile(ctx, reconcileRequest)
				if err != nil {
					return err
				}

				pod := new(corev1.Pod)
				err = k8sClient.Get(ctx, reconcileRequest.NamespacedName, pod)
				if kerrors.IsNotFound(err) {
					return err
				}
				if err != nil {
					return err
				}
				if !pod.DeletionTimestamp.IsZero() {
					if err := k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)); err != nil {
						return err
					}
					return fmt.Errorf("listener pod is terminating")
				}
				if pod.UID == oldPodUID {
					return fmt.Errorf("listener pod has not been recreated")
				}
				if pod.Labels["arc.test/listener-label"] != "desired" ||
					pod.Annotations[AnnotationKeyListenerConfigResourceVersion] == "stale" {
					return fmt.Errorf("replacement listener pod has stale metadata")
				}
				return nil
			},
			autoscalingListenerTestTimeout,
			autoscalingListenerTestInterval,
		).Should(Succeed())
		Expect(podPatchAttempts.Load()).To(BeZero(), "the replacement listener pod should not need a metadata patch")
	}

	It("recreates an evicted listener pod with metadata drift when pod patches are forbidden", func() {
		recoverDeadPod(true, true)
	})

	It("recreates a terminated listener pod with metadata drift when pod patches are forbidden", func() {
		recoverDeadPod(false, true)
	})

	It("recreates a terminated listener pod with metadata drift without a patch failure", func() {
		recoverDeadPod(false, false)
	})
})

var _ = Describe("Test AutoScalingListener controller with proxy", func() {
	var ctx context.Context
	var mgr ctrl.Manager
	var autoscalingNS *corev1.Namespace
	var autoscalingRunnerSet *v1alpha1.AutoscalingRunnerSet
	var configSecret *corev1.Secret
	var autoscalingListener *v1alpha1.AutoscalingListener

	createRunnerSetAndListener := func(proxy *v1alpha1.ProxyConfig) {
		min := 1
		max := 10
		autoscalingRunnerSet = &v1alpha1.AutoscalingRunnerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asrs",
				Namespace: autoscalingNS.Name,
			},
			Spec: v1alpha1.AutoscalingRunnerSetSpec{
				GitHubConfigUrl:    "https://github.com/owner/repo",
				GitHubConfigSecret: configSecret.Name,
				MaxRunners:         &max,
				MinRunners:         &min,
				Proxy:              proxy,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "runner",
								Image: "ghcr.io/actions/runner",
							},
						},
					},
				},
			},
		}

		err := k8sClient.Create(ctx, autoscalingRunnerSet)
		Expect(err).NotTo(HaveOccurred(), "failed to create AutoScalingRunnerSet")

		autoscalingListener = &v1alpha1.AutoscalingListener{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asl",
				Namespace: autoscalingNS.Name,
			},
			Spec: v1alpha1.AutoscalingListenerSpec{
				GitHubConfigURL:               "https://github.com/owner/repo",
				GitHubConfigSecret:            configSecret.Name,
				RunnerScaleSetID:              1,
				AutoscalingRunnerSetNamespace: autoscalingRunnerSet.Namespace,
				AutoscalingRunnerSetName:      autoscalingRunnerSet.Name,
				EphemeralRunnerSetName:        "test-ers",
				MaxRunners:                    10,
				MinRunners:                    1,
				Image:                         "ghcr.io/owner/repo",
				Proxy:                         proxy,
			},
		}

		err = k8sClient.Create(ctx, autoscalingListener)
		Expect(err).NotTo(HaveOccurred(), "failed to create AutoScalingListener")
	}

	BeforeEach(func() {
		ctx = context.Background()
		autoscalingNS, mgr = createNamespace(GinkgoT(), k8sClient)
		configSecret = createDefaultSecret(GinkgoT(), k8sClient, autoscalingNS.Name)
		secretResolver := secretresolver.New(mgr.GetClient(), scalefake.NewMultiClient())

		rb := ResourceBuilder{
			ResourceCache:  newTestResourceCache(),
			SecretResolver: secretResolver,
		}

		controller := &AutoscalingListenerReconciler{
			Client:          mgr.GetClient(),
			Scheme:          mgr.GetScheme(),
			Log:             logf.Log,
			ResourceBuilder: rb,
		}
		err := controller.SetupWithManager(mgr)
		Expect(err).NotTo(HaveOccurred(), "failed to setup controller")

		startManagers(GinkgoT(), mgr)
	})

	It("should create a secret in the listener namespace containing proxy details, use it to populate env vars on the pod and should delete it as part of cleanup", func() {
		proxyCredentials := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "proxy-credentials",
				Namespace: autoscalingNS.Name,
			},
			Data: map[string][]byte{
				"username": []byte("test"),
				"password": []byte("password"),
			},
		}

		err := k8sClient.Create(ctx, proxyCredentials)
		Expect(err).NotTo(HaveOccurred(), "failed to create proxy credentials secret")

		proxy := &v1alpha1.ProxyConfig{
			HTTP: &v1alpha1.ProxyServerConfig{
				Url:                 "http://localhost:8080",
				CredentialSecretRef: "proxy-credentials",
			},
			HTTPS: &v1alpha1.ProxyServerConfig{
				Url:                 "https://localhost:8443",
				CredentialSecretRef: "proxy-credentials",
			},
			NoProxy: []string{
				"example.com",
				"example.org",
			},
		}

		createRunnerSetAndListener(proxy)

		var proxySecret corev1.Secret
		Eventually(
			func(g Gomega) {
				err := k8sClient.Get(
					ctx,
					types.NamespacedName{Name: proxyListenerSecretName(autoscalingListener), Namespace: autoscalingNS.Name},
					&proxySecret,
				)
				g.Expect(err).NotTo(HaveOccurred(), "failed to get secret")
				expected, err := autoscalingListener.Spec.Proxy.ToSecretData(func(s string) (*corev1.Secret, error) {
					var secret corev1.Secret
					err := k8sClient.Get(ctx, types.NamespacedName{Name: s, Namespace: autoscalingNS.Name}, &secret)
					if err != nil {
						return nil, err
					}
					return &secret, nil
				})
				g.Expect(err).NotTo(HaveOccurred(), "failed to convert proxy config to secret data")
				g.Expect(proxySecret.Data).To(Equal(expected))
			},
			autoscalingRunnerSetTestTimeout,
			autoscalingRunnerSetTestInterval,
		).Should(Succeed(), "failed to create secret with proxy details")

		// wait for listener pod to be created
		Eventually(
			func(g Gomega) {
				pod := new(corev1.Pod)
				err := k8sClient.Get(
					ctx,
					client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace},
					pod,
				)
				g.Expect(err).NotTo(HaveOccurred(), "failed to get pod")

				g.Expect(pod.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
					Name: "http_proxy",
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: proxyListenerSecretName(autoscalingListener)},
							Key:                  "http_proxy",
						},
					},
				}), "http_proxy environment variable not found")

				g.Expect(pod.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
					Name: "https_proxy",
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: proxyListenerSecretName(autoscalingListener)},
							Key:                  "https_proxy",
						},
					},
				}), "https_proxy environment variable not found")

				g.Expect(pod.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
					Name: "no_proxy",
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: proxyListenerSecretName(autoscalingListener)},
							Key:                  "no_proxy",
						},
					},
				}), "no_proxy environment variable not found")
			},
			autoscalingListenerTestTimeout,
			autoscalingListenerTestInterval,
		).Should(Succeed(), "failed to create listener pod with proxy details")

		// Delete the AutoScalingListener
		err = k8sClient.Delete(ctx, autoscalingListener)
		Expect(err).NotTo(HaveOccurred(), "failed to delete test AutoScalingListener")

		Eventually(
			func(g Gomega) {
				var proxySecret corev1.Secret
				err := k8sClient.Get(
					ctx,
					types.NamespacedName{Name: proxyListenerSecretName(autoscalingListener), Namespace: autoscalingNS.Name},
					&proxySecret,
				)
				g.Expect(kerrors.IsNotFound(err)).To(BeTrue())
			},
			autoscalingListenerTestTimeout,
			autoscalingListenerTestInterval,
		).Should(Succeed(), "failed to delete secret with proxy details")
	})

	It("should propagate rotated proxy credentials into the mirror proxy secret and recreate the listener pod", func() {
		proxyCredentials := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "proxy-credentials",
				Namespace: autoscalingNS.Name,
			},
			Data: map[string][]byte{
				"username": []byte("test"),
				"password": []byte("password"),
			},
		}

		err := k8sClient.Create(ctx, proxyCredentials)
		Expect(err).NotTo(HaveOccurred(), "failed to create proxy credentials secret")

		proxy := &v1alpha1.ProxyConfig{
			HTTP: &v1alpha1.ProxyServerConfig{
				Url:                 "http://localhost:8080",
				CredentialSecretRef: "proxy-credentials",
			},
			HTTPS: &v1alpha1.ProxyServerConfig{
				Url:                 "https://localhost:8443",
				CredentialSecretRef: "proxy-credentials",
			},
			NoProxy: []string{
				"example.com",
				"example.org",
			},
		}

		createRunnerSetAndListener(proxy)

		var proxySecret corev1.Secret
		Eventually(
			func(g Gomega) {
				err := k8sClient.Get(
					ctx,
					types.NamespacedName{Name: proxyListenerSecretName(autoscalingListener), Namespace: autoscalingNS.Name},
					&proxySecret,
				)
				g.Expect(err).NotTo(HaveOccurred(), "failed to get secret")
			},
			autoscalingListenerTestTimeout,
			autoscalingListenerTestInterval,
		).Should(Succeed(), "failed to create secret with proxy details")

		// The pod must exist before the rotation, otherwise there is nothing
		// to recreate and the test would pass against a controller that only
		// updates the secret.
		pod := new(corev1.Pod)
		Eventually(
			func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
				g.Expect(err).NotTo(HaveOccurred(), "failed to get listener pod")
				g.Expect(pod.Annotations).To(HaveKeyWithValue(AnnotationKeyListenerProxySecretResourceVersion, proxySecret.ResourceVersion),
					"listener pod should record the proxy secret it was created from")
			},
			autoscalingListenerTestTimeout,
			autoscalingListenerTestInterval,
		).Should(Succeed(), "failed to create listener pod")
		oldPodUID := pod.UID

		currentCredentials := new(corev1.Secret)
		err = k8sClient.Get(ctx, types.NamespacedName{Name: proxyCredentials.Name, Namespace: autoscalingNS.Name}, currentCredentials)
		Expect(err).NotTo(HaveOccurred(), "failed to get proxy credentials secret")
		updatedCredentials := currentCredentials.DeepCopy()
		updatedCredentials.Data["password"] = []byte("rotated-password")
		err = k8sClient.Update(ctx, updatedCredentials)
		Expect(err).NotTo(HaveOccurred(), "failed to update proxy credentials secret")

		// The credentials secret is not watched, so trigger a reconcile by
		// mutating the listener.
		current := new(v1alpha1.AutoscalingListener)
		err = k8sClient.Get(ctx, types.NamespacedName{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, current)
		Expect(err).NotTo(HaveOccurred(), "failed to get AutoScalingListener")
		updated := current.DeepCopy()
		if updated.Labels == nil {
			updated.Labels = map[string]string{}
		}
		updated.Labels["arc.test/rotate"] = "true"
		err = k8sClient.Patch(ctx, updated, client.MergeFrom(current))
		Expect(err).NotTo(HaveOccurred(), "failed to patch AutoScalingListener to trigger reconcile")

		expected, err := proxy.ToSecretData(func(string) (*corev1.Secret, error) {
			return updatedCredentials, nil
		})
		Expect(err).NotTo(HaveOccurred(), "failed to convert proxy config to secret data")

		var rotatedProxySecret corev1.Secret
		Eventually(
			func(g Gomega) {
				err := k8sClient.Get(
					ctx,
					types.NamespacedName{Name: proxyListenerSecretName(autoscalingListener), Namespace: autoscalingNS.Name},
					&rotatedProxySecret,
				)
				g.Expect(err).NotTo(HaveOccurred(), "failed to get secret")
				g.Expect(rotatedProxySecret.Data).To(Equal(expected), "mirror proxy secret should reflect the rotated credentials")
			},
			autoscalingListenerTestTimeout,
			autoscalingListenerTestInterval,
		).Should(Succeed(), "failed to propagate rotated proxy credentials")

		Eventually(
			func(g Gomega) {
				pod := new(corev1.Pod)
				err := k8sClient.Get(ctx, client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace}, pod)
				g.Expect(err).NotTo(HaveOccurred(), "failed to get listener pod")
				g.Expect(pod.UID).NotTo(Equal(oldPodUID), "listener pod should be recreated after the proxy credentials rotate")
				g.Expect(pod.Annotations).To(HaveKeyWithValue(AnnotationKeyListenerProxySecretResourceVersion, rotatedProxySecret.ResourceVersion),
					"recreated listener pod should record the rotated proxy secret")
			},
			autoscalingListenerTestTimeout,
			autoscalingListenerTestInterval,
		).Should(Succeed(), "failed to recreate the listener pod with the rotated proxy credentials")
	})
})

var _ = Describe("Test AutoScalingListener controller with template modification", func() {
	var ctx context.Context
	var mgr ctrl.Manager
	var autoscalingNS *corev1.Namespace
	var autoscalingRunnerSet *v1alpha1.AutoscalingRunnerSet
	var configSecret *corev1.Secret
	var autoscalingListener *v1alpha1.AutoscalingListener

	createRunnerSetAndListener := func(listenerTemplate *corev1.PodTemplateSpec) {
		min := 1
		max := 10
		autoscalingRunnerSet = &v1alpha1.AutoscalingRunnerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asrs",
				Namespace: autoscalingNS.Name,
			},
			Spec: v1alpha1.AutoscalingRunnerSetSpec{
				GitHubConfigUrl:    "https://github.com/owner/repo",
				GitHubConfigSecret: configSecret.Name,
				MaxRunners:         &max,
				MinRunners:         &min,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "runner",
								Image: "ghcr.io/actions/runner",
							},
						},
					},
				},
				ListenerTemplate: listenerTemplate,
			},
		}

		err := k8sClient.Create(ctx, autoscalingRunnerSet)
		Expect(err).NotTo(HaveOccurred(), "failed to create AutoScalingRunnerSet")

		autoscalingListener = &v1alpha1.AutoscalingListener{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asl",
				Namespace: autoscalingNS.Name,
			},
			Spec: v1alpha1.AutoscalingListenerSpec{
				GitHubConfigURL:               "https://github.com/owner/repo",
				GitHubConfigSecret:            configSecret.Name,
				RunnerScaleSetID:              1,
				AutoscalingRunnerSetNamespace: autoscalingRunnerSet.Namespace,
				AutoscalingRunnerSetName:      autoscalingRunnerSet.Name,
				EphemeralRunnerSetName:        "test-ers",
				MaxRunners:                    10,
				MinRunners:                    1,
				Image:                         "ghcr.io/owner/repo",
				Template:                      listenerTemplate,
			},
		}

		err = k8sClient.Create(ctx, autoscalingListener)
		Expect(err).NotTo(HaveOccurred(), "failed to create AutoScalingListener")
	}

	BeforeEach(func() {
		ctx = context.Background()
		autoscalingNS, mgr = createNamespace(GinkgoT(), k8sClient)
		configSecret = createDefaultSecret(GinkgoT(), k8sClient, autoscalingNS.Name)

		secretResolver := secretresolver.New(mgr.GetClient(), scalefake.NewMultiClient())

		rb := ResourceBuilder{
			ResourceCache:  newTestResourceCache(),
			SecretResolver: secretResolver,
		}

		controller := &AutoscalingListenerReconciler{
			Client:          mgr.GetClient(),
			Scheme:          mgr.GetScheme(),
			Log:             logf.Log,
			ResourceBuilder: rb,
		}
		err := controller.SetupWithManager(mgr)
		Expect(err).NotTo(HaveOccurred(), "failed to setup controller")

		startManagers(GinkgoT(), mgr)
	})

	It("Should create listener pod with modified spec", func() {
		runAsUser1001 := int64(1001)
		runAsUser1000 := int64(1000)
		tmpl := &corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					"test-annotation-key": "test-annotation-value",
				},
				Labels: map[string]string{
					"test-label-key": "test-label-value",
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:            autoscalingListenerContainerName,
						ImagePullPolicy: corev1.PullAlways,
						SecurityContext: &corev1.SecurityContext{
							RunAsUser: &runAsUser1001,
						},
					},
					{
						Name:            "sidecar",
						ImagePullPolicy: corev1.PullIfNotPresent,
						Image:           "busybox",
					},
				},
				SecurityContext: &corev1.PodSecurityContext{
					RunAsUser: &runAsUser1000,
				},
			},
		}

		createRunnerSetAndListener(tmpl)

		// wait for listener pod to be created
		Eventually(
			func(g Gomega) {
				pod := new(corev1.Pod)
				err := k8sClient.Get(
					ctx,
					client.ObjectKey{Name: autoscalingListener.Name, Namespace: autoscalingListener.Namespace},
					pod,
				)
				g.Expect(err).NotTo(HaveOccurred(), "failed to get pod")

				g.Expect(pod.ObjectMeta.Annotations).To(HaveKeyWithValue("test-annotation-key", "test-annotation-value"), "pod annotations should be copied from runner set template")
				g.Expect(pod.ObjectMeta.Labels).To(HaveKeyWithValue("test-label-key", "test-label-value"), "pod labels should be copied from runner set template")
			},
			autoscalingListenerTestTimeout,
			autoscalingListenerTestInterval,
		).Should(Succeed(), "failed to create listener pod with proxy details")

		// Delete the AutoScalingListener
		err := k8sClient.Delete(ctx, autoscalingListener)
		Expect(err).NotTo(HaveOccurred(), "failed to delete test AutoScalingListener")

		Eventually(
			func(g Gomega) {
				var proxySecret corev1.Secret
				err := k8sClient.Get(
					ctx,
					types.NamespacedName{Name: proxyListenerSecretName(autoscalingListener), Namespace: autoscalingNS.Name},
					&proxySecret,
				)
				g.Expect(kerrors.IsNotFound(err)).To(BeTrue())
			},
			autoscalingListenerTestTimeout,
			autoscalingListenerTestInterval,
		).Should(Succeed(), "failed to delete secret with proxy details")
	})
})

var _ = Describe("Test GitHub Server TLS configuration", func() {
	var ctx context.Context
	var mgr ctrl.Manager
	var autoscalingNS *corev1.Namespace
	var autoscalingRunnerSet *v1alpha1.AutoscalingRunnerSet
	var configSecret *corev1.Secret
	var autoscalingListener *v1alpha1.AutoscalingListener
	var rootCAConfigMap *corev1.ConfigMap

	BeforeEach(func() {
		ctx = context.Background()
		autoscalingNS, mgr = createNamespace(GinkgoT(), k8sClient)
		configSecret = createDefaultSecret(GinkgoT(), k8sClient, autoscalingNS.Name)

		secretResolver := secretresolver.New(mgr.GetClient(), scalefake.NewMultiClient())

		rb := ResourceBuilder{
			ResourceCache:  newTestResourceCache(),
			SecretResolver: secretResolver,
		}

		cert, err := os.ReadFile(filepath.Join(
			"../../",
			"github",
			"actions",
			"testdata",
			"rootCA.crt",
		))
		Expect(err).NotTo(HaveOccurred(), "failed to read root CA cert")
		rootCAConfigMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "root-ca-configmap",
				Namespace: autoscalingNS.Name,
			},
			Data: map[string]string{
				"rootCA.crt": string(cert),
			},
		}
		err = k8sClient.Create(ctx, rootCAConfigMap)
		Expect(err).NotTo(HaveOccurred(), "failed to create configmap with root CAs")

		controller := &AutoscalingListenerReconciler{
			Client:          mgr.GetClient(),
			Scheme:          mgr.GetScheme(),
			Log:             logf.Log,
			ResourceBuilder: rb,
		}
		err = controller.SetupWithManager(mgr)
		Expect(err).NotTo(HaveOccurred(), "failed to setup controller")

		min := 1
		max := 10
		autoscalingRunnerSet = &v1alpha1.AutoscalingRunnerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asrs",
				Namespace: autoscalingNS.Name,
			},
			Spec: v1alpha1.AutoscalingRunnerSetSpec{
				GitHubConfigUrl:    "https://github.com/owner/repo",
				GitHubConfigSecret: configSecret.Name,
				GitHubServerTLS: &v1alpha1.TLSConfig{
					CertificateFrom: &v1alpha1.TLSCertificateSource{
						ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: rootCAConfigMap.Name,
							},
							Key: "rootCA.crt",
						},
					},
				},
				MaxRunners: &max,
				MinRunners: &min,
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "runner",
								Image: "ghcr.io/actions/runner",
							},
						},
					},
				},
			},
		}

		err = k8sClient.Create(ctx, autoscalingRunnerSet)
		Expect(err).NotTo(HaveOccurred(), "failed to create AutoScalingRunnerSet")

		autoscalingListener = &v1alpha1.AutoscalingListener{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-asl",
				Namespace: autoscalingNS.Name,
			},
			Spec: v1alpha1.AutoscalingListenerSpec{
				GitHubConfigURL:    "https://github.com/owner/repo",
				GitHubConfigSecret: configSecret.Name,
				GitHubServerTLS: &v1alpha1.TLSConfig{
					CertificateFrom: &v1alpha1.TLSCertificateSource{
						ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: rootCAConfigMap.Name,
							},
							Key: "rootCA.crt",
						},
					},
				},
				RunnerScaleSetID:              1,
				AutoscalingRunnerSetNamespace: autoscalingRunnerSet.Namespace,
				AutoscalingRunnerSetName:      autoscalingRunnerSet.Name,
				EphemeralRunnerSetName:        "test-ers",
				MaxRunners:                    10,
				MinRunners:                    1,
				Image:                         "ghcr.io/owner/repo",
			},
		}

		err = k8sClient.Create(ctx, autoscalingListener)
		Expect(err).NotTo(HaveOccurred(), "failed to create AutoScalingListener")

		startManagers(GinkgoT(), mgr)
	})

	Context("When creating a new AutoScalingListener", func() {
		It("It should set the certificates in the config of the pod", func() {
			config := new(corev1.Secret)
			Eventually(
				func(g Gomega) {
					err := k8sClient.Get(
						ctx,
						client.ObjectKey{
							Name:      scaleSetListenerConfigName(autoscalingListener),
							Namespace: autoscalingListener.Namespace,
						},
						config,
					)

					g.Expect(err).NotTo(HaveOccurred(), "failed to get pod")

					g.Expect(config.Data["config.json"]).ToNot(BeEmpty(), "listener configuration file should not be empty")

					var listenerConfig ghalistenerconfig.Config
					err = json.Unmarshal(config.Data["config.json"], &listenerConfig)
					g.Expect(err).NotTo(HaveOccurred(), "failed to parse listener configuration file")

					cert, err := os.ReadFile(filepath.Join(
						"../../",
						"github",
						"actions",
						"testdata",
						"rootCA.crt",
					))
					g.Expect(err).NotTo(HaveOccurred(), "failed to read rootCA.crt")

					g.Expect(listenerConfig.ServerRootCA).To(
						BeEquivalentTo(string(cert)),
						"GITHUB_SERVER_ROOT_CA should be the rootCA.crt",
					)
				},
			).
				WithTimeout(autoscalingRunnerSetTestTimeout).
				WithPolling(autoscalingListenerTestInterval).
				Should(Succeed(), "failed to create pod with volume and env variable")
		})
	})
})
