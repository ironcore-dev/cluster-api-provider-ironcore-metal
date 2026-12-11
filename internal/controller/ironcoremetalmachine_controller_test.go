// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	gomegatypes "github.com/onsi/gomega/types"
	. "sigs.k8s.io/controller-runtime/pkg/envtest/komega"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterapiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiv1beta2 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	"sigs.k8s.io/cluster-api/util"

	infrav1alpha1 "github.com/ironcore-dev/cluster-api-provider-ironcore-metal/api/v1alpha1"
	"github.com/ironcore-dev/controller-utils/clientutils"
	metalv1alpha1 "github.com/ironcore-dev/metal-operator/api/v1alpha1"
)

const (
	ironcoreMetalMachine = "IroncoreMetalMachine"
	ipamAPIGroup         = "ipam.cluster.x-k8s.io"
	ipPoolKind           = "GlobalInClusterIPPool"
)

// haveCondition matches an object whose status has a condition of the given
// type, status and reason.
func haveCondition(conditionType string, status metav1.ConditionStatus, reason string) gomegatypes.GomegaMatcher {
	return HaveField("Status.Conditions", ContainElement(SatisfyAll(
		HaveField("Type", conditionType),
		HaveField("Status", status),
		HaveField("Reason", reason),
	)))
}

// initPausedCondition runs the first reconcile of an IroncoreMetalMachine if
// its Paused condition has not been set yet.
//
// paused.EnsurePausedCondition patches the Paused condition and returns early
// whenever that condition changes, relying on the resulting watch event to
// re-enqueue the object. These tests call Reconcile directly, so the reconcile
// that only initialises the Paused condition has to be done explicitly before
// a spec can exercise the rest of the reconcile logic.
//
// If the condition is already set (e.g. the object is reused across specs),
// a reconcile would run the full reconcile logic, so it is skipped.
func initPausedCondition(ctx context.Context, r *IroncoreMetalMachineReconciler, metalMachine *infrav1alpha1.IroncoreMetalMachine) {
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), metalMachine)).To(Succeed())
	if apimeta.FindStatusCondition(metalMachine.Status.Conditions, clusterapiv1beta2.PausedCondition) != nil {
		return
	}

	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(metalMachine)})
	Expect(err).NotTo(HaveOccurred())

	Eventually(Object(metalMachine)).Should(HaveField("Status.Conditions", ContainElement(
		HaveField("Type", clusterapiv1beta2.PausedCondition),
	)))
}

var _ = Describe("IroncoreMetalMachine Controller", func() {
	When("all resources are present to reconcile", func() {
		const namespace = "default"

		var (
			ctx                  = context.Background()
			secret               *corev1.Secret
			metalCluster         *infrav1alpha1.IroncoreMetalCluster
			cluster              *clusterapiv1beta2.Cluster
			machine              *clusterapiv1beta2.Machine
			metalMachine         *infrav1alpha1.IroncoreMetalMachine
			controllerReconciler *IroncoreMetalMachineReconciler
			metalSecretNN        = types.NamespacedName{}

			get = func(obj client.Object) error {
				return k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)
			}

			expectIgnition = func(expected string) {
				metalSecret := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, metalSecretNN, metalSecret)).To(Succeed())
				Expect(metalSecret.Data).To(HaveKey(DefaultIgnitionSecretKeyName))
				Expect(metalSecret.Data[DefaultIgnitionSecretKeyName]).To(Equal([]byte(expected)))
			}

			getOwnerReferences = func(obj client.Object) []metav1.OwnerReference {
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
				return obj.GetOwnerReferences()
			}
		)

		BeforeEach(func() {
			secret = &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secret",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					bootstrapDataKey: []byte(fmt.Sprintf(`{"name": "%s"}`, metalHostnamePlaceholder)),
				},
			}

			metalCluster = &infrav1alpha1.IroncoreMetalCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "metal-cluster",
					Namespace: namespace,
				},
				Spec: infrav1alpha1.IroncoreMetalClusterSpec{
					ControlPlaneEndpoint: clusterapiv1beta2.APIEndpoint{
						Host: testHost,
					},
					ClusterNetwork: clusterapiv1beta2.ClusterNetwork{
						ServiceDomain: testServiceDomain,
					},
				},
			}

			cluster = &clusterapiv1beta2.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cluster",
					Namespace: namespace,
				},
				Spec: clusterapiv1beta2.ClusterSpec{
					InfrastructureRef: clusterapiv1beta2.ContractVersionedObjectReference{
						APIGroup: infrav1alpha1.GroupVersion.Group,
						Kind:     "IroncoreMetalCluster",
						Name:     metalCluster.Name,
					},
				},
			}

			machine = &clusterapiv1beta2.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "machine",
					Namespace: namespace,
					Labels:    map[string]string{clusterapiv1beta2.ClusterNameLabel: cluster.Name},
				},
				Spec: clusterapiv1beta2.MachineSpec{
					ClusterName: cluster.Name,
					Bootstrap: clusterapiv1beta2.Bootstrap{
						DataSecretName: &secret.Name,
					},
					InfrastructureRef: clusterapiv1beta2.ContractVersionedObjectReference{
						Kind:     ironcoreMetalMachine,
						Name:     "test-capi-machine",
						APIGroup: "infrastructure.cluster.x-k8s.io",
					},
				},
			}

			metalMachine = &infrav1alpha1.IroncoreMetalMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "metal-machine",
					Namespace: namespace,
				},
			}

			metalSecretNN = types.NamespacedName{Name: fmt.Sprintf("ignition-%s", secret.Name), Namespace: namespace}

			controllerReconciler = &IroncoreMetalMachineReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}
		})

		JustBeforeEach(func() {
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			Expect(k8sClient.Create(ctx, metalCluster)).To(Succeed())
			Eventually(func() error {
				if err := get(metalCluster); err != nil {
					return err
				}
				metalCluster.Status.Ready = true
				return k8sClient.Status().Update(ctx, metalCluster)
			}).Should(Succeed())
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			Eventually(func() error {
				if err := get(cluster); err != nil {
					return err
				}
				infraProvisionedFlag := true
				cluster.Status.Initialization.InfrastructureProvisioned = &infraProvisionedFlag
				return k8sClient.Status().Update(ctx, cluster)
			}).Should(Succeed())
			Expect(k8sClient.Create(ctx, machine)).To(Succeed())
			Expect(controllerutil.SetOwnerReference(machine, metalMachine, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, metalMachine)).To(Succeed())
			Eventually(func() error {
				if err := get(metalMachine); err != nil {
					return err
				}
				return clientutils.PatchAddFinalizer(ctx, k8sClient, metalMachine, IroncoreMetalMachineFinalizer)
			}).Should(Succeed())

			initPausedCondition(ctx, controllerReconciler, metalMachine)
		})

		AfterEach(func() {
			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
			Expect(k8sClient.Delete(ctx, metalCluster)).To(Succeed())
			Expect(k8sClient.Delete(ctx, cluster)).To(Succeed())
			Expect(k8sClient.Delete(ctx, machine)).To(Succeed())
			if err := get(metalMachine); err == nil {
				Expect(clientutils.PatchRemoveFinalizer(ctx, k8sClient, metalMachine, IroncoreMetalMachineFinalizer)).To(Succeed())
				Expect(k8sClient.Delete(ctx, metalMachine)).To(Succeed())

				// Not every spec gets far enough to create these.
				serverClaim := &metalv1alpha1.ServerClaim{ObjectMeta: metav1.ObjectMeta{Name: metalMachine.Name, Namespace: metalMachine.Namespace}}
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, serverClaim))).To(Succeed())

				metalSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: metalSecretNN.Name, Namespace: metalSecretNN.Namespace}}
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, metalSecret))).To(Succeed())
			}
		})

		It("should create the ignition secret", func() {
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())

			expectIgnition(`{"name":"metal-machine"}`)

			By("Reporting the conditions while waiting for the ServerClaim to be bound")
			Expect(get(metalMachine)).To(Succeed())
			Expect(metalMachine).To(SatisfyAll(
				haveCondition(infrav1alpha1.IroncoreMetalMachineIPAddressesReadyCondition, metav1.ConditionTrue, infrav1alpha1.IroncoreMetalMachineIPAddressesNotRequiredReason),
				haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineServerClaimWaitingForBoundReason),
				haveCondition(infrav1alpha1.IroncoreMetalMachineReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineNotReadyReason),
			))

			By("Setting status.observedGeneration")
			Expect(metalMachine.Status.ObservedGeneration).To(Equal(metalMachine.Generation))
		})

		When("the bootstrap data is not valid JSON", func() {
			BeforeEach(func() {
				secret.Data[bootstrapDataKey] = []byte("not-json")
			})

			It("should report IgnitionFailed on the ServerClaimReady condition", func() {
				_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).To(HaveOccurred())

				Expect(get(metalMachine)).To(Succeed())
				Expect(metalMachine).To(SatisfyAll(
					haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineServerClaimIgnitionFailedReason),
					haveCondition(infrav1alpha1.IroncoreMetalMachineReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineNotReadyReason),
				))

				By("Not creating the ServerClaim")
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), &metalv1alpha1.ServerClaim{}))).To(BeTrue())
			})
		})

		It("should set the Paused condition to False when neither the machine nor the cluster is paused", func() {
			Expect(get(metalMachine)).To(Succeed())
			Expect(metalMachine).To(haveCondition(clusterapiv1beta2.PausedCondition, metav1.ConditionFalse, clusterapiv1beta2.NotPausedReason))
		})

		When("the IroncoreMetalMachine is paused", func() {
			BeforeEach(func() {
				metalMachine.Annotations = map[string]string{clusterapiv1beta2.PausedAnnotation: "true"}
			})

			It("should set the Paused condition to True and not reconcile", func() {
				Expect(get(metalMachine)).To(Succeed())
				Expect(metalMachine).To(haveCondition(clusterapiv1beta2.PausedCondition, metav1.ConditionTrue, clusterapiv1beta2.PausedReason))

				By("Reconciling again while paused")
				out, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(ctrl.Result{}))

				By("Not creating the ignition secret or the ServerClaim")
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, metalSecretNN, &corev1.Secret{}))).To(BeTrue())
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), &metalv1alpha1.ServerClaim{}))).To(BeTrue())

				Expect(get(metalMachine)).To(Succeed())
				Expect(metalMachine.Status.Initialization.Provisioned).To(BeNil())
			})

			It("should set the Paused condition to False and reconcile after unpausing", func() {
				Eventually(Update(metalMachine, func() {
					delete(metalMachine.Annotations, clusterapiv1beta2.PausedAnnotation)
				})).Should(Succeed())

				By("Flipping the Paused condition on the first reconcile after unpausing")
				_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(get(metalMachine)).To(Succeed())
				Expect(metalMachine).To(haveCondition(clusterapiv1beta2.PausedCondition, metav1.ConditionFalse, clusterapiv1beta2.NotPausedReason))

				By("Reconciling normally on the next reconcile")
				_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())
				expectIgnition(`{"name":"metal-machine"}`)
			})
		})

		When("the owning Cluster is paused", func() {
			BeforeEach(func() {
				cluster.Spec.Paused = ptr.To(true)
			})

			It("should set the Paused condition to True and not reconcile", func() {
				Expect(get(metalMachine)).To(Succeed())
				Expect(metalMachine).To(haveCondition(clusterapiv1beta2.PausedCondition, metav1.ConditionTrue, clusterapiv1beta2.PausedReason))

				By("Reconciling again while paused")
				out, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(ctrl.Result{}))

				By("Not creating the ignition secret or the ServerClaim")
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, metalSecretNN, &corev1.Secret{}))).To(BeTrue())
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), &metalv1alpha1.ServerClaim{}))).To(BeTrue())
			})
		})

		It("should retry when the bootstrap data secret is not available yet", func() {
			missingSecretName := "missing-bootstrap-secret"
			Eventually(Update(machine, func() {
				machine.Spec.Bootstrap.DataSecretName = &missingSecretName
			})).Should(Succeed())

			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(infrav1alpha1.DefaultReconcilerRequeue))

			Expect(get(metalMachine)).To(Succeed())
			Expect(metalMachine).To(haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineServerClaimWaitingForBootstrapDataReason))
		})

		It("should fail when a ServerClaim exists but is not controlled by this IroncoreMetalMachine", func() {
			orphanClaim := &metalv1alpha1.ServerClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      metalMachine.Name,
					Namespace: metalMachine.Namespace,
				},
				Spec: metalv1alpha1.ServerClaimSpec{
					Power: metalv1alpha1.PowerOn,
					Image: "test-image",
				},
			}
			Expect(k8sClient.Create(ctx, orphanClaim)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, orphanClaim))).To(Succeed())
			})

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not controlled by"))

			Expect(get(metalMachine)).To(Succeed())
			Expect(metalMachine).To(haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionUnknown, infrav1alpha1.IroncoreMetalMachineServerClaimInternalErrorReason))
		})

		It("should not report an unowned replacement ServerClaim as bound once the machine is provisioned", func() {
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())

			serverClaim := &metalv1alpha1.ServerClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)).To(Succeed())
			serverClaim.Status.Phase = metalv1alpha1.PhaseBound
			Expect(k8sClient.Status().Update(ctx, serverClaim)).To(Succeed())

			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() bool {
				Expect(get(metalMachine)).To(Succeed())
				return metalMachine.Status.Initialization.Provisioned != nil && *metalMachine.Status.Initialization.Provisioned
			}).Should(BeTrue())

			By("Replacing the ServerClaim with a bound one this machine doesn't control")
			Expect(k8sClient.Delete(ctx, serverClaim)).To(Succeed())
			replacement := &metalv1alpha1.ServerClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      metalMachine.Name,
					Namespace: metalMachine.Namespace,
				},
				Spec: metalv1alpha1.ServerClaimSpec{
					Power: metalv1alpha1.PowerOn,
					Image: "test-image",
				},
			}
			Eventually(func() error {
				return k8sClient.Create(ctx, replacement)
			}).Should(Succeed())
			replacement.Status.Phase = metalv1alpha1.PhaseBound
			Expect(k8sClient.Status().Update(ctx, replacement)).To(Succeed())

			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not controlled by"))

			Expect(get(metalMachine)).To(Succeed())
			Expect(metalMachine).To(SatisfyAll(
				haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionUnknown, infrav1alpha1.IroncoreMetalMachineServerClaimInternalErrorReason),
				haveCondition(infrav1alpha1.IroncoreMetalMachineReadyCondition, metav1.ConditionUnknown, infrav1alpha1.IroncoreMetalMachineReadyUnknownReason),
			))

			By("Not adopting the replacement")
			Expect(get(replacement)).To(Succeed())
			Expect(metav1.IsControlledBy(replacement, metalMachine)).To(BeFalse())
		})

		It("should reconcile an existing ServerClaim without fetching the bootstrap data secret", func() {
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())

			serverClaim := &metalv1alpha1.ServerClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)).To(Succeed())
			serverClaim.Status.Phase = metalv1alpha1.PhaseBound
			Expect(k8sClient.Status().Update(ctx, serverClaim)).To(Succeed())

			missingSecretName := "missing-bootstrap-secret"
			Eventually(Update(machine, func() {
				machine.Spec.Bootstrap.DataSecretName = &missingSecretName
			})).Should(Succeed())

			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
			Eventually(func() bool {
				Expect(get(metalMachine)).To(Succeed())
				return metalMachine.Status.Initialization.Provisioned != nil && *metalMachine.Status.Initialization.Provisioned
			}).Should(BeTrue())
		})

		It("should skip reconciliation once the machine is already provisioned", func() {
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())

			serverClaim := &metalv1alpha1.ServerClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)).To(Succeed())
			serverClaim.Status.Phase = metalv1alpha1.PhaseBound
			Expect(k8sClient.Status().Update(ctx, serverClaim)).To(Succeed())

			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() bool {
				Expect(get(metalMachine)).To(Succeed())
				return metalMachine.Status.Initialization.Provisioned != nil && *metalMachine.Status.Initialization.Provisioned
			}).Should(BeTrue())
			Expect(metalMachine).To(haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionTrue, infrav1alpha1.IroncoreMetalMachineServerClaimBoundReason))

			// Deleting the ServerClaim must not trigger recreation while provisioned.
			Expect(k8sClient.Delete(ctx, serverClaim)).To(Succeed())
			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			recreated := &metalv1alpha1.ServerClaim{}
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), recreated))).To(BeTrue())

			By("Reporting that the ServerClaim no longer exists")
			Expect(get(metalMachine)).To(Succeed())
			Expect(metalMachine).To(SatisfyAll(
				haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineServerClaimNotFoundReason),
				haveCondition(infrav1alpha1.IroncoreMetalMachineReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineNotReadyReason),
			))
			Expect(metalMachine.Status.Initialization.Provisioned).To(HaveValue(BeTrue()))
		})

		It("should repair a missing ProviderID once the machine is already provisioned", func() {
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())

			serverClaim := &metalv1alpha1.ServerClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)).To(Succeed())
			serverClaim.Status.Phase = metalv1alpha1.PhaseBound
			Expect(k8sClient.Status().Update(ctx, serverClaim)).To(Succeed())

			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() bool {
				Expect(get(metalMachine)).To(Succeed())
				return metalMachine.Status.Initialization.Provisioned != nil && *metalMachine.Status.Initialization.Provisioned
			}).Should(BeTrue())

			// Simulate a spec patch that failed while the status patch succeeded.
			Eventually(Update(metalMachine, func() {
				metalMachine.Spec.ProviderID = ""
			})).Should(Succeed())

			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(metalMachine),
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(get(metalMachine)).To(Succeed())
			Expect(metalMachine.Spec.ProviderID).To(Equal(fmt.Sprintf("metal://%s/%s", namespace, metalMachine.Name)))
		})

		It("should map an IroncoreMetalCluster using the owning Cluster name before it is ready", func() {
			ownerCluster := cluster.DeepCopy()
			ownerCluster.Name = "owner-cluster"
			infrastructureCluster := metalCluster.DeepCopy()
			infrastructureCluster.Name = "infrastructure-cluster"
			Expect(controllerutil.SetControllerReference(ownerCluster, infrastructureCluster, k8sClient.Scheme())).To(Succeed())
			ownedMetalMachine := metalMachine.DeepCopy()
			ownedMetalMachine.Labels = map[string]string{
				clusterapiv1beta2.ClusterNameLabel: ownerCluster.Name,
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(k8sClient.Scheme()).
				WithRESTMapper(k8sClient.RESTMapper()).
				WithObjects(ownerCluster, infrastructureCluster, ownedMetalMachine).
				Build()

			clusterToMachines, err := util.ClusterToTypedObjectsMapper(fakeClient, &infrav1alpha1.IroncoreMetalMachineList{}, k8sClient.Scheme())
			Expect(err).NotTo(HaveOccurred())

			mapperReconciler := &IroncoreMetalMachineReconciler{
				Client: fakeClient,
				Scheme: k8sClient.Scheme(),
			}
			mapper := mapperReconciler.metalClusterToMachines(ctx, clusterToMachines)
			Expect(mapper(ctx, infrastructureCluster)).To(ContainElement(ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: namespace,
				Name:      metalMachine.Name,
			}}))
		})

		When("the metadata is present in the metal machine", func() {
			BeforeEach(func() {
				metalMachine.Spec.Metadata = &apiextensionsv1.JSON{
					Raw: []byte(`{"foo": "bar"}`),
				}
			})

			It("should create the ignition secret with the metadata", func() {
				_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())

				ign := base64.StdEncoding.EncodeToString([]byte(`{"foo":"bar"}`))
				expectIgnition(
					`{"name":"metal-machine","storage":{"files":[{"contents":{"compression":"","source":"data:;base64,` +
						ign + `"},"filesystem":"root","mode":420,"path":"/var/lib/metal-cloud-config/metadata"}]}}`)
			})
		})
		When("delete machine", func() {
			It("should delete", func() {
				Expect(k8sClient.Delete(ctx, metalMachine)).To(Succeed())
				result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(metalMachine)})
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(BeZero())
				Expect(result.RequeueAfter).To(Equal(time.Duration(0)))
				err = k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), metalMachine)

				Expect(err).To(HaveOccurred())
				Expect(apierrors.IsNotFound(err)).To(BeTrue())
			})
		})
		When("the referenced IroncoreMetalCluster does not exist", func() {
			BeforeEach(func() {
				cluster.Spec.InfrastructureRef.Name = "missing-metal-cluster"
			})

			It("should not add the finalizer, so the machine can still be deleted", func() {
				// The shared setup adds the finalizer by hand; start without it.
				Expect(clientutils.PatchRemoveFinalizer(ctx, k8sClient, metalMachine, IroncoreMetalMachineFinalizer)).To(Succeed())

				result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				Expect(get(metalMachine)).To(Succeed())
				Expect(metalMachine.Finalizers).NotTo(ContainElement(IroncoreMetalMachineFinalizer))

				By("Deleting the machine without the IroncoreMetalCluster")
				Expect(k8sClient.Delete(ctx, metalMachine)).To(Succeed())
				Eventually(func() bool {
					return apierrors.IsNotFound(get(metalMachine))
				}).Should(BeTrue())
			})
		})
		When("the ipam config is present in the metal machine", func() {
			const metadataKey = "meta-key"

			var (
				ipAddressClaim *capiv1beta2.IPAddressClaim
				ipAddress      *capiv1beta2.IPAddress
			)

			// reconcileWithIPAM runs the first reconcile, which only creates the
			// IPAddressClaim and returns while waiting for IPAM, then fulfils the
			// claim the way an IPAM provider would, and reconciles again.
			// Use it for any spec that expects objects created after IP allocation
			// (ignition secret, ServerClaim, ProviderID).
			reconcileWithIPAM := func() {
				req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(metalMachine)}

				out, err := controllerReconciler.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(ctrl.Result{}))

				// Simulate the IPAM provider allocating the address.
				Eventually(UpdateStatus(ipAddressClaim, func() {
					ipAddressClaim.Status.AddressRef.Name = ipAddress.Name
				})).Should(Succeed())

				out, err = controllerReconciler.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(ctrl.Result{}))
			}

			BeforeEach(func() {
				ipAddressClaim = &capiv1beta2.IPAddressClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("%s-%s", metalMachine.Name, metadataKey),
						Namespace: namespace,
					},
				}

				prefix := int32(24)
				ipAddress = &capiv1beta2.IPAddress{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "ip-address",
						Namespace: namespace,
					},
					Spec: capiv1beta2.IPAddressSpec{
						Address: "10.11.12.13",
						Prefix:  &prefix,
						Gateway: "10.11.12.1",
						ClaimRef: capiv1beta2.IPAddressClaimReference{
							Name: ipAddressClaim.Name,
						},
						PoolRef: capiv1beta2.IPPoolReference{
							Name:     "test-ip-pool",
							Kind:     ipPoolKind,
							APIGroup: ipamAPIGroup,
						},
					},
				}

				metalMachine.Spec.IPAMConfig = []infrav1alpha1.IPAMConfig{{
					MetadataKey: metadataKey,
					IPAMRef: &infrav1alpha1.IPAMObjectReference{
						Name:     "pool",
						APIGroup: ipamAPIGroup,
						Kind:     ipPoolKind,
					},
				}}

				Expect(k8sClient.Create(ctx, ipAddress)).To(Succeed())
			})

			AfterEach(func() {
				Expect(k8sClient.Delete(ctx, ipAddress)).To(Succeed())
				Expect(k8sClient.Delete(ctx, ipAddressClaim)).To(Succeed())
			})

			It("should create the ignition secret with the ip address", func() {
				reconcileWithIPAM()

				ign := base64.StdEncoding.EncodeToString([]byte(`{"meta-key":{"gateway":"10.11.12.1","ip":"10.11.12.13","prefix":24}}`))
				expectIgnition(
					`{"name":"metal-machine","storage":{"files":[{"contents":{"compression":"","source":"data:;base64,` +
						ign + `"},"filesystem":"root","mode":420,"path":"/var/lib/metal-cloud-config/metadata"}]}}`)
			})

			It("should set the owner reference on the ip address claim", func() {
				reconcileWithIPAM()

				serverClaim := &metalv1alpha1.ServerClaim{}
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)).To(Succeed())
				Eventually(Object(ipAddressClaim)).Should(SatisfyAll(
					HaveField("Labels", HaveKeyWithValue(LabelKeyServerClaimName, serverClaim.Name)),
					HaveField("Labels", HaveKeyWithValue(LabelKeyServerClaimNamespace, serverClaim.Namespace)),
					HaveField("OwnerReferences", ContainElement(
						metav1.OwnerReference{
							APIVersion: metalv1alpha1.GroupVersion.String(),
							Kind:       serverClaimKind,
							Name:       serverClaim.Name,
							UID:        serverClaim.UID,
						},
					))))
			})

			It("should repair the owner reference on an existing IP address claim", func() {
				reconcileWithIPAM()

				Eventually(Update(ipAddressClaim, func() {
					ipAddressClaim.OwnerReferences = nil
				})).Should(Succeed())

				_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())

				serverClaim := &metalv1alpha1.ServerClaim{}
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)).To(Succeed())
				Eventually(Object(ipAddressClaim)).Should(HaveField("OwnerReferences", ContainElement(
					metav1.OwnerReference{
						APIVersion: metalv1alpha1.GroupVersion.String(),
						Kind:       serverClaimKind,
						Name:       serverClaim.Name,
						UID:        serverClaim.UID,
					},
				)))
			})

			It("should set the owner reference on the ip address", func() {
				reconcileWithIPAM()

				Eventually(func() []metav1.OwnerReference {
					return getOwnerReferences(ipAddress)
				}).Should(ContainElement(metav1.OwnerReference{
					APIVersion: infrav1alpha1.GroupVersion.String(),
					Kind:       ironcoreMetalMachine,
					Name:       metalMachine.Name,
					UID:        metalMachine.UID,
				}))
			})

			When("the metadata is present in the metal machine", func() {
				BeforeEach(func() {
					metalMachine.Spec.Metadata = &apiextensionsv1.JSON{
						Raw: []byte(`{"foo": "bar"}`),
					}
				})

				It("should create the ignition secret with the ip address and the metadata", func() {
					reconcileWithIPAM()

					ign := base64.StdEncoding.EncodeToString([]byte(`{"foo":"bar","meta-key":{"gateway":"10.11.12.1","ip":"10.11.12.13","prefix":24}}`))
					expectIgnition(
						`{"name":"metal-machine","storage":{"files":[{"contents":{"compression":"","source":"data:;base64,` +
							ign + `"},"filesystem":"root","mode":420,"path":"/var/lib/metal-cloud-config/metadata"}]}}`)
				})
			})
			It("should wait without error or requeue until the IPAddressClaim is fulfilled", func() {
				out, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(ctrl.Result{}))

				By("Creating the IPAddressClaim with the machine labels")
				Eventually(Object(ipAddressClaim)).Should(SatisfyAll(
					HaveField("Labels", HaveKeyWithValue(LabelKeyServerClaimName, metalMachine.Name)),
					HaveField("Labels", HaveKeyWithValue(LabelKeyServerClaimNamespace, metalMachine.Namespace)),
				))

				By("Not creating the ServerClaim before the address is allocated")
				serverClaim := &metalv1alpha1.ServerClaim{}
				err = k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)
				Expect(apierrors.IsNotFound(err)).To(BeTrue())

				By("Reporting that the machine waits for the IP address allocation")
				Expect(get(metalMachine)).To(Succeed())
				Expect(metalMachine).To(SatisfyAll(
					haveCondition(infrav1alpha1.IroncoreMetalMachineIPAddressesReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineIPAddressesWaitingForAllocationReason),
					haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineServerClaimWaitingForIPAddressesReason),
					haveCondition(infrav1alpha1.IroncoreMetalMachineReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineNotReadyReason),
				))
			})

			It("should report IPAddressClaimFailed when the IPAddressClaim belongs to another machine", func() {
				ipAddressClaim.Labels = map[string]string{
					LabelKeyServerClaimName:      "other-machine",
					LabelKeyServerClaimNamespace: namespace,
				}
				ipAddressClaim.Spec.PoolRef = capiv1beta2.IPPoolReference{
					Name:     "pool",
					APIGroup: ipamAPIGroup,
					Kind:     ipPoolKind,
				}
				Expect(k8sClient.Create(ctx, ipAddressClaim)).To(Succeed())

				_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).To(HaveOccurred())

				Expect(get(metalMachine)).To(Succeed())
				Expect(metalMachine).To(SatisfyAll(
					haveCondition(infrav1alpha1.IroncoreMetalMachineIPAddressesReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineIPAddressClaimFailedReason),
					haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineServerClaimWaitingForIPAddressesReason),
					haveCondition(infrav1alpha1.IroncoreMetalMachineReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineNotReadyReason),
				))
			})
			It("should set ProviderID and Ready status when ServerClaim is bound", func() {
				// Creates the IPAddressClaim, then (once fulfilled) the ServerClaim.
				// The claim isn't bound yet, so no requeue: the ServerClaim watch
				// re-triggers the reconcile.
				reconcileWithIPAM()

				// get created server claim to then bound it
				serverClaim := &metalv1alpha1.ServerClaim{}
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)).To(Succeed())

				// bound it ( in real cluster metal-operator does this)
				serverClaim.Status.Phase = metalv1alpha1.PhaseBound
				Expect(k8sClient.Status().Update(ctx, serverClaim)).To(Succeed())

				// 2nd call - now controller can see that ServerClaim is bound
				out, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})

				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(ctrl.Result{}))

				// fetch updated machine
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), metalMachine)).To(Succeed())

				// build expected like here https://github.com/ironcore-dev/cluster-api-provider-ironcore-metal/blob/main/internal/controller/ironcoremetalmachine_controller.go#L492
				expectedProviderID := fmt.Sprintf("metal://%s/%s", serverClaim.Namespace, serverClaim.Name)

				Eventually(Object(metalMachine)).Should(HaveField("Spec.ProviderID", Equal(expectedProviderID)))

				// check status for v1beta1 contract (Deprecated, but we still use it)
				Eventually(Object(metalMachine)).Should(HaveField("Status.Ready", BeTrue()))

				// check status for v1beta2 contract
				Expect(metalMachine.Status.Initialization).NotTo(BeNil())
				Expect(*metalMachine.Status.Initialization.Provisioned).To(BeTrue())

				By("Reporting all conditions as ready")
				Expect(metalMachine).To(SatisfyAll(
					haveCondition(infrav1alpha1.IroncoreMetalMachineIPAddressesReadyCondition, metav1.ConditionTrue, infrav1alpha1.IroncoreMetalMachineIPAddressesReadyReason),
					haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionTrue, infrav1alpha1.IroncoreMetalMachineServerClaimBoundReason),
					haveCondition(infrav1alpha1.IroncoreMetalMachineReadyCondition, metav1.ConditionTrue, infrav1alpha1.IroncoreMetalMachineReadyReason),
				))
			})

			When("the tolerations are present in the metal machine", func() {
				BeforeEach(func() {
					metalMachine.Spec.Tolerations = []metalv1alpha1.Toleration{
						{
							Key:      "metal.ironcore.dev/maintenance",
							Operator: metalv1alpha1.TolerationOperatorEqual,
							Value:    "true",
							Effect:   metalv1alpha1.TaintEffectNoBind,
						},
						{
							Key:      "metal.ironcore.dev/reserved",
							Operator: metalv1alpha1.TolerationOperatorExists,
						},
					}
				})

				It("should create the ServerClaim with the tolerations", func() {
					reconcileWithIPAM()

					serverClaim := &metalv1alpha1.ServerClaim{
						ObjectMeta: metav1.ObjectMeta{
							Name:      metalMachine.Name,
							Namespace: namespace,
						},
					}
					Eventually(Object(serverClaim)).Should(
						HaveField("Spec.Tolerations", Equal(metalMachine.Spec.Tolerations)))
				})
			})

			It("should create the ServerClaim without tolerations when none are set", func() {
				reconcileWithIPAM()

				serverClaim := &metalv1alpha1.ServerClaim{}
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)).To(Succeed())
				Expect(serverClaim.Spec.Tolerations).To(BeEmpty())
			})

		})
	})
})

var _ = Describe("IroncoreMetalMachine Controller", func() {
	When("not all resources are present to reconcile and fail", func() {
		const namespace = "default"

		var (
			ctx                  = context.Background()
			secret               *corev1.Secret
			metalCluster         *infrav1alpha1.IroncoreMetalCluster
			cluster              *clusterapiv1beta2.Cluster
			machine              *clusterapiv1beta2.Machine
			metalMachine         *infrav1alpha1.IroncoreMetalMachine
			metalMachineOwner    *infrav1alpha1.IroncoreMetalMachine
			controllerReconciler *IroncoreMetalMachineReconciler
			createOnce           bool
		)

		BeforeEach(func() {
			secret = &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secret-test",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					bootstrapDataKey: []byte(fmt.Sprintf(`{"name": "%s"}`, metalHostnamePlaceholder)),
				},
			}
			metalCluster = &infrav1alpha1.IroncoreMetalCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "metal-cluster",
					Namespace: namespace,
				},
				Spec: infrav1alpha1.IroncoreMetalClusterSpec{
					ControlPlaneEndpoint: clusterapiv1beta2.APIEndpoint{
						Host: testHost,
					},
					ClusterNetwork: clusterapiv1beta2.ClusterNetwork{
						ServiceDomain: testServiceDomain,
					},
				},
			}

			cluster = &clusterapiv1beta2.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cluster",
					Namespace: namespace,
				},
				Spec: clusterapiv1beta2.ClusterSpec{
					InfrastructureRef: clusterapiv1beta2.ContractVersionedObjectReference{
						APIGroup: infrav1alpha1.GroupVersion.Group,
						Kind:     "IroncoreMetalCluster",
						Name:     metalCluster.Name,
					},
				},
			}

			machine = &clusterapiv1beta2.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "machine-test",
					Namespace: namespace,
					Labels:    map[string]string{clusterapiv1beta2.ClusterNameLabel: cluster.Name},
				},
				Spec: clusterapiv1beta2.MachineSpec{
					ClusterName: cluster.Name,
					Bootstrap: clusterapiv1beta2.Bootstrap{
						DataSecretName: &secret.Name,
					},
					InfrastructureRef: clusterapiv1beta2.ContractVersionedObjectReference{
						Kind:     ironcoreMetalMachine,
						Name:     "test-capi-machine2",
						APIGroup: "infrastructure.cluster.x-k8s.io",
					},
				},
			}

			metalMachineOwner = &infrav1alpha1.IroncoreMetalMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "metal-machine-test-owner",
					Namespace: namespace,
				},
			}
			metalMachine = &infrav1alpha1.IroncoreMetalMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "metal-machine-test",
					Namespace: namespace,
				},
			}
			controllerReconciler = &IroncoreMetalMachineReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}
		})

		JustBeforeEach(func() {
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			Expect(k8sClient.Create(ctx, metalCluster)).To(Succeed())
			Eventually(UpdateStatus(metalCluster, func() {
				metalCluster.Status.Ready = true
			})).Should(Succeed())
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			Eventually(UpdateStatus(cluster, func() {
				infraProvisionedFlag := true
				cluster.Status.Initialization.InfrastructureProvisioned = &infraProvisionedFlag
			})).Should(Succeed())
			Expect(k8sClient.Create(ctx, machine)).To(Succeed())
			Expect(controllerutil.SetOwnerReference(machine, metalMachine, k8sClient.Scheme())).To(Succeed())
			if !createOnce {
				Expect(k8sClient.Create(ctx, metalMachine)).To(Succeed())
				Eventually(func() error {
					return clientutils.PatchAddFinalizer(ctx, k8sClient, metalMachine, IroncoreMetalMachineFinalizer)
				}).Should(Succeed())
				Expect(controllerutil.SetOwnerReference(machine, metalMachineOwner, k8sClient.Scheme())).To(Succeed())
				Expect(k8sClient.Create(ctx, metalMachineOwner)).To(Succeed())
				Eventually(func() error {
					return clientutils.PatchAddFinalizer(ctx, k8sClient, metalMachineOwner, IroncoreMetalMachineFinalizer)
				}).Should(Succeed())
				createOnce = true
			}

			initPausedCondition(ctx, controllerReconciler, metalMachine)
		})

		AfterEach(func() {
			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
			Expect(k8sClient.Delete(ctx, metalCluster)).To(Succeed())
			Expect(k8sClient.Delete(ctx, cluster)).To(Succeed())
			Expect(k8sClient.Delete(ctx, machine)).To(Succeed())
		})
		When("no owner set", func() {
			It("should pass with empty", func() {

				Eventually(Update(metalMachineOwner, func() {
					metalMachineOwner.OwnerReferences = []metav1.OwnerReference{}
				})).To(Succeed())
				out, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachineOwner),
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(ctrl.Result{}))
				Expect(k8sClient.Delete(ctx, metalMachineOwner)).To(Succeed())
			})
		})
		When("no cluster label", func() {
			It("should return empty ", func() {
				Eventually(Update(machine, func() {
					machine.Labels = map[string]string{}
				})).Should(Succeed())

				out, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(ctrl.Result{}))

				serverClaim := &metalv1alpha1.ServerClaim{}
				err = k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)

				Expect(err).To(HaveOccurred())
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "ServerClaim should not exist because of early return")
			})
		})
		When("cluster infrastructure is not provisioned", func() {
			It("should return without requeue and not create resources", func() {
				Eventually(UpdateStatus(cluster, func() {
					cluster.Status.Initialization.InfrastructureProvisioned = ptr.To(false)
				})).Should(Succeed())

				out, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())
				// No requeue: the Cluster watch enqueues the machine once
				// infrastructure becomes provisioned.
				Expect(out).To(Equal(ctrl.Result{}))

				serverClaim := &metalv1alpha1.ServerClaim{}
				err = k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), serverClaim)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "ServerClaim should not exist before infrastructure is provisioned")

				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), metalMachine)).To(Succeed())
				Expect(metalMachine.Status.Initialization.Provisioned).To(BeNil())
				Expect(metalMachine).To(SatisfyAll(
					haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineServerClaimWaitingForClusterInfrastructureReadyReason),
					haveCondition(infrav1alpha1.IroncoreMetalMachineReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineNotReadyReason),
				))
			})
		})
		When("bootstrap data is empty", func() {
			It("should return empty and not create resources", func() {
				Eventually(Update(machine, func() {
					machine.Spec.Bootstrap.DataSecretName = nil
					machine.Spec.Bootstrap.ConfigRef = clusterapiv1beta2.ContractVersionedObjectReference{
						APIGroup: "bootstrap.cluster.x-k8s.io",
						Kind:     "dummy-kind",
						Name:     "dummy-config",
					}
				})).Should(Succeed())
				out, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(metalMachine),
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(Equal(ctrl.Result{}))

				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(metalMachine), metalMachine)).To(Succeed())
				Expect(metalMachine).To(SatisfyAll(
					haveCondition(infrav1alpha1.IroncoreMetalMachineServerClaimReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineServerClaimWaitingForBootstrapDataReason),
					haveCondition(infrav1alpha1.IroncoreMetalMachineReadyCondition, metav1.ConditionFalse, infrav1alpha1.IroncoreMetalMachineNotReadyReason),
				))
			})
		})
	})
})
