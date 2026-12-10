/*
Copyright 2025.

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
	"strings"

	"github.com/fluxcd/pkg/apis/meta"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openmcp-project/controller-utils/pkg/clusters"
	"github.com/openmcp-project/extensibility-utils/pkg/objectmanager"
	"github.com/openmcp-project/extensibility-utils/pkg/objectmanager/flux"
	"github.com/openmcp-project/extensibility-utils/pkg/objectmanager/secret"

	"github.com/openmcp-project/controller-utils/pkg/controller/smartrequeue"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"

	ctrlerrors "github.com/openmcp-project/controller-utils/pkg/errors"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/remoteplacement"

	apiv1alpha1 "github.com/openmcp-project/service-provider-external-secrets/api/v1alpha1"
	"github.com/openmcp-project/service-provider-external-secrets/pkg/externalsecrets"
)

const conditionReasonError = "ReconcileError"

// ExternalSecretsOperatorReconciler reconciles a ExternalSecretsOperator object
type ExternalSecretsOperatorReconciler struct {
	// OnboardingCluster is the cluster where this controller watches ExternalSecretsOperator resources and reacts to their changes.
	OnboardingCluster *clusters.Cluster
	// PlatformCluster is the cluster where this controller is deployed and configured.
	PlatformCluster *clusters.Cluster
	// PodNamespace is the namespace where this controller is deployed in.
	PodNamespace string
	// Placement selects where the managed External Secrets controllers run.
	Placement remoteplacement.Placement
	// Requeue is used for smart requeuing
	Requeue *smartrequeue.Store
}

// CreateOrUpdate is called on every add or update event
func (r *ExternalSecretsOperatorReconciler) CreateOrUpdate(ctx context.Context, obj *apiv1alpha1.ExternalSecretsOperator, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (ctrl.Result, error) {
	mgr, err := r.createObjectManager(ctx, obj, pc, clusters)
	if err != nil {
		return r.Requeue.For(obj).ReturnError(updateStatusError(obj, err))
	}
	reconcileResult, err := mgr.Apply(ctx)
	obj.Status.Resources = reconcileResult.ManagedObjects()
	if err != nil {
		return r.Requeue.For(obj).ReturnError(updateStatusError(obj, err))
	}
	if obj.Status.ObservedGeneration != obj.Generation {
		// exit early to prevent missing status transitions of managed resources
		serviceprovider.StatusProgressing(obj, "Reconciling", "Reconcile in progress")
		return r.Requeue.For(obj).IsProgressing()
	}
	if reconcileResult.Requeue {
		serviceprovider.StatusProgressing(obj, "Reconciling", "Reconcile in progress")
		return r.Requeue.For(obj).IsProgressing()
	}
	serviceprovider.StatusReady(obj)
	return r.Requeue.For(obj).IsStable()
}

// Delete is called on every delete event
func (r *ExternalSecretsOperatorReconciler) Delete(ctx context.Context, obj *apiv1alpha1.ExternalSecretsOperator, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (ctrl.Result, error) {
	mgr, err := r.createObjectManager(ctx, obj, pc, clusters)
	if err != nil {
		return r.Requeue.For(obj).ReturnError(updateStatusError(obj, err))
	}
	reconcileResult, err := mgr.Delete(ctx)
	obj.Status.Resources = reconcileResult.ManagedObjects()
	if err != nil {
		return r.Requeue.For(obj).ReturnError(updateStatusError(obj, err))
	}
	serviceprovider.StatusTerminating(obj)
	if reconcileResult.Requeue {
		return r.Requeue.For(obj).IsProgressing()
	}
	return r.Requeue.For(obj).StopRequeue()
}

func updateStatusError(obj *apiv1alpha1.ExternalSecretsOperator, err error) error {
	if obj.DeletionTimestamp.IsZero() {
		serviceprovider.StatusProgressing(obj, conditionReasonError, userErrorMessage(err))
	} else {
		serviceprovider.StatusTerminatingWithReason(obj, conditionReasonError, userErrorMessage(err))
	}
	return ctrlerrors.IgnoreInvalidUserInput(err)
}

// userErrorMessage extracts only the user-facing portion of an error for status reporting.
func userErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	var messages []string
	if errors.Is(err, objectmanager.ErrReconcileManagedObjects) {
		messages = append(messages, objectmanager.ErrReconcileManagedObjects.Error())
	}
	if errors.Is(err, objectmanager.ErrCleanup) {
		messages = append(messages, objectmanager.ErrCleanup.Error())
	}
	if len(messages) == 0 {
		messages = append(messages, "internal reconcile error — check controller logs")
	}
	return strings.Join(messages, "; ")
}

func (r *ExternalSecretsOperatorReconciler) createObjectManager(ctx context.Context, obj *apiv1alpha1.ExternalSecretsOperator, pc *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (objectmanager.Manager, error) {
	tenantNamespace, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	if err != nil {
		return nil, fmt.Errorf("failed to determine tenant namespace for external secrets deployment: %w", err)
	}
	// select the requested version from the provider config
	esoVersion, err := selectExternalSecretsVersion(obj.Spec.Version, pc)
	if err != nil {
		return nil, err
	}
	helmValues, err := externalsecrets.ExtractHelmValues(esoVersion.HelmValues)
	if err != nil {
		return nil, fmt.Errorf("failed to extract helm values: %w", err)
	}
	platformCluster := objectmanager.NewCluster(r.PlatformCluster, tenantNamespace, objectmanager.PlatformCluster)
	controllersOnPlatform := r.Placement.IsPlatform()
	externalSecretsNamespace := installationNamespace(externalsecrets.DefaultNamespace, helmValues.NamespaceOverride, tenantNamespace, controllersOnPlatform)
	mcpCluster := objectmanager.NewCluster(clusters.MCPCluster, externalSecretsNamespace, objectmanager.ManagedControlPlane)
	controllerCluster := mcpCluster
	var credential, remoteNamespace objectmanager.Object
	if controllersOnPlatform {
		for _, imagePullSecret := range helmValues.Global.ImagePullSecrets {
			if imagePullSecret.Name == externalsecrets.RemoteCredentialName {
				return nil, fmt.Errorf("imagePullSecret %q collides with reserved MCP credential secret name", imagePullSecret.Name)
			}
		}
		credBytes, err := r.configureRemoteVersion(ctx, obj.DeletionTimestamp.IsZero(), &esoVersion, tenantNamespace, clusters.MCPAccessSecretKey)
		if err != nil {
			return nil, err
		}
		controllerCluster = platformCluster
		remoteNamespace = externalsecrets.ManageNamespace(mcpCluster, tenantNamespace)
		if len(credBytes) > 0 {
			credential = externalsecrets.ManageMCPCredentialBytes(controllerCluster, credBytes)
		} else {
			credential = externalsecrets.ManageMCPCredential(controllerCluster, r.PlatformCluster.Client(), clusters.MCPAccessSecretKey)
		}
	}
	// sync image pull secrets from platform cluster to controller cluster
	err = r.manageImagePullSecrets(platformCluster, controllerCluster, helmValues, externalSecretsNamespace)
	if err != nil {
		return nil, err
	}
	// sync chart pull secrets within platform cluster from pod namespace to tenant namespace
	prefixedChartPullSecret, err := r.manageChartPullSecret(platformCluster, esoVersion, tenantNamespace)
	if err != nil {
		return nil, err
	}
	if controllersOnPlatform && prefixedChartPullSecret == externalsecrets.RemoteCredentialName {
		return nil, fmt.Errorf("chartPullSecret %q collides with reserved MCP credential secret name %q", esoVersion.ChartPullSecret, externalsecrets.RemoteCredentialName)
	}
	if controllersOnPlatform {
		externalsecrets.ManageRemoteHelmRelease(externalsecrets.RemoteHelmReleaseParams{
			Cluster:             platformCluster,
			TargetNamespace:     externalSecretsNamespace,
			ChartURL:            ptr.Deref(esoVersion.ChartURL, externalsecrets.DefaultChartURL),
			ChartVersion:        esoVersion.ChartVersion,
			ChartPullSecretName: prefixedChartPullSecret,
			Interval:            pc.PollInterval(),
			Values:              esoVersion.HelmValues,
			RemoteNamespace:     remoteNamespace,
			RemoteCredential:    credential,
		})
	} else {
		err = flux.ManageHelmRelease(platformCluster, &flux.HelmRelease{
			Name:      externalsecrets.HelmReleaseName,
			Namespace: externalSecretsNamespace,
			ChartSource: flux.OCIRepository{
				Name:         externalsecrets.OCIRepositoryName,
				ChartURL:     ptr.Deref(esoVersion.ChartURL, externalsecrets.DefaultChartURL),
				ChartVersion: esoVersion.ChartVersion,
			},
		},
			flux.WithKubeConfig(meta.KubeConfigReference{SecretRef: &meta.SecretKeyReference{Name: clusters.MCPAccessSecretKey.Name, Key: remoteplacement.KubeconfigSecretKey}}),
			flux.WithChartPullSecret(prefixedChartPullSecret),
			flux.WithValues(esoVersion.HelmValues),
			flux.WithOCIRepoInterval(pc.PollInterval()),
			flux.WithHelmReleaseInterval(pc.PollInterval()))
		if err != nil {
			return nil, fmt.Errorf("configuring Flux resources: %w", err)
		}
	}
	mgr := objectmanager.NewManager(externalsecrets.LabelManagedByValue)
	mgr.AddCluster(mcpCluster)
	mgr.AddCluster(platformCluster)

	var platformSecretsToKeep []corev1.LocalObjectReference
	if prefixedChartPullSecret != "" {
		platformSecretsToKeep = append(platformSecretsToKeep, corev1.LocalObjectReference{Name: prefixedChartPullSecret})
	}
	if controllersOnPlatform {
		platformSecretsToKeep = append(platformSecretsToKeep, helmValues.Global.ImagePullSecrets...)
		platformSecretsToKeep = append(platformSecretsToKeep, corev1.LocalObjectReference{Name: externalsecrets.RemoteCredentialName})
	}

	platformSecretCleaner := secret.NewCleaner(platformCluster, pc.Name, tenantNamespace, platformSecretsToKeep)
	mgr.AddCleaner(platformSecretCleaner)
	if !controllersOnPlatform {
		controlPlaneSecretCleaner := secret.NewCleaner(controllerCluster, pc.Name, externalSecretsNamespace, helmValues.Global.ImagePullSecrets)
		mgr.AddCleaner(controlPlaneSecretCleaner)
	}

	return mgr, nil
}

// manageImagePullSecrets registers copies of the image pull secrets from the
// platform cluster's pod namespace into the MCP cluster's ESO namespace.
func (r *ExternalSecretsOperatorReconciler) manageImagePullSecrets(platformCluster, mcpCluster objectmanager.Cluster, helmValues *externalsecrets.HelmValues, externalSecretsNamespace string) error {
	for _, imagePullSecret := range helmValues.Global.ImagePullSecrets {
		err := secret.ManagePullSecret(mcpCluster, secret.CopyConfig{
			SourceClient:    platformCluster.Client(),
			SourceName:      imagePullSecret.Name,
			SourceNamespace: r.PodNamespace,
			TargetNamespace: externalSecretsNamespace,
			TargetName:      imagePullSecret.Name,
		})
		if err != nil {
			return fmt.Errorf("configuring imagepullsecret: %w", err)
		}
	}
	return nil
}

// manageChartPullSecret registers a prefixed copy of the chart pull secret within
// the platform cluster (pod namespace -> tenant namespace) and returns the prefixed
// name, or an empty string if no chart pull secret is configured.
func (r *ExternalSecretsOperatorReconciler) manageChartPullSecret(platformCluster objectmanager.Cluster, esoVersion apiv1alpha1.ExternalSecretsVersion, tenantNamespace string) (string, error) {
	sourceSecret := esoVersion.ChartPullSecret
	if sourceSecret == "" {
		return "", nil
	}
	prefixedChartPullSecret, err := secret.PrefixName(sourceSecret, externalsecrets.ChartPullSecretPrefix)
	if err != nil {
		return "", fmt.Errorf("error generating secret name: %w", err)
	}
	err = secret.ManagePullSecret(platformCluster, secret.CopyConfig{
		SourceClient:    platformCluster.Client(),
		SourceName:      sourceSecret,
		SourceNamespace: r.PodNamespace,
		TargetNamespace: tenantNamespace,
		TargetName:      prefixedChartPullSecret,
	})
	if err != nil {
		return "", fmt.Errorf("configuring chartpullsecret: %w", err)
	}
	return prefixedChartPullSecret, nil
}

func selectExternalSecretsVersion(requestedVersion string, pc *apiv1alpha1.ProviderConfig) (apiv1alpha1.ExternalSecretsVersion, error) {
	for _, configVersion := range pc.Spec.Versions {
		if configVersion.Version == requestedVersion {
			return configVersion, nil
		}
	}
	return apiv1alpha1.ExternalSecretsVersion{}, fmt.Errorf("%w: requested version (%s) is not available", ctrlerrors.ErrInvalidUserInput, requestedVersion)
}
func installationNamespace(defaultNamespace, override, tenantNamespace string, onPlatform bool) string {
	if onPlatform {
		return tenantNamespace
	}
	if override != "" {
		return override
	}
	return defaultNamespace
}

func (r *ExternalSecretsOperatorReconciler) configureRemoteVersion(ctx context.Context, active bool, version *apiv1alpha1.ExternalSecretsVersion, namespace string, key client.ObjectKey) ([]byte, error) {
	var data []byte
	hash := ""
	var err error
	if active {
		data, hash, err = remoteplacement.ReadCredential(ctx, r.PlatformCluster.Client(), key)
		if err != nil {
			return nil, err
		}
	}
	version.HelmValues, err = externalsecrets.ConfigureRemoteMCPControllers(version.HelmValues, externalsecrets.RemoteCredentialName, namespace, hash)
	return data, err
}
