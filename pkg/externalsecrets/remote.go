// Copyright 2026.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package externalsecrets

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/openmcp-project/extensibility-utils/pkg/objectmanager"
	objflux "github.com/openmcp-project/extensibility-utils/pkg/objectmanager/flux"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/remoteplacement"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RemoteHelmReleaseParams configures OCIRepository and HelmRelease objects for
// platform-placed ESO controllers targeting a remote MCP API.
type RemoteHelmReleaseParams struct {
	Cluster             objectmanager.Cluster
	TargetNamespace     string
	ChartURL            string
	ChartVersion        string
	ChartPullSecretName string
	Interval            time.Duration
	Values              *apiextensionsv1.JSON
	RemoteNamespace     objectmanager.Object
	RemoteCredential    objectmanager.Object
}

// ManageRemoteHelmRelease registers the OCIRepository and HelmRelease on the platform cluster
// with KubeConfig omitted and DependsOn ordered so Helm uninstalls before the MCP credential is deleted.
func ManageRemoteHelmRelease(p RemoteHelmReleaseParams) {
	ociRepo := objectmanager.NewObject(&sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      OCIRepositoryName,
			Namespace: p.Cluster.DefaultNamespace(),
		},
	}, objectmanager.ObjectConfig{
		ReconcileFunc: func(_ context.Context, o client.Object) error {
			repo, ok := o.(*sourcev1.OCIRepository)
			if !ok {
				return fmt.Errorf("expected *sourcev1.OCIRepository, got %T", o)
			}
			repo.Spec = sourcev1.OCIRepositorySpec{
				Interval: &metav1.Duration{Duration: p.Interval},
				URL:      p.ChartURL,
				Reference: &sourcev1.OCIRepositoryRef{
					Tag: p.ChartVersion,
				},
				LayerSelector: &sourcev1.OCILayerSelector{
					MediaType: "application/vnd.cncf.helm.chart.content.v1.tar+gzip",
					Operation: "extract",
				},
			}
			if p.ChartPullSecretName != "" {
				repo.Spec.SecretRef = &meta.LocalObjectReference{Name: p.ChartPullSecretName}
			}
			return nil
		},
		DeletionPolicy: objectmanager.Delete,
		StatusFunc:     objflux.Status,
	})
	p.Cluster.AddObject(ociRepo)

	deps := []objectmanager.Object{ociRepo}
	if p.RemoteNamespace != nil {
		deps = append(deps, p.RemoteNamespace)
	}
	if p.RemoteCredential != nil {
		deps = append(deps, p.RemoteCredential)
	}

	helmRelease := objectmanager.NewObject(&helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      HelmReleaseName,
			Namespace: p.Cluster.DefaultNamespace(),
		},
	}, objectmanager.ObjectConfig{
		ReconcileFunc: func(_ context.Context, o client.Object) error {
			hr, ok := o.(*helmv2.HelmRelease)
			if !ok {
				return fmt.Errorf("expected *helmv2.HelmRelease, got %T", o)
			}
			hr.Spec = helmv2.HelmReleaseSpec{
				Interval: metav1.Duration{Duration: p.Interval},
				ChartRef: &helmv2.CrossNamespaceSourceReference{
					Kind:      "OCIRepository",
					Name:      OCIRepositoryName,
					Namespace: p.Cluster.DefaultNamespace(),
				},
				Install: &helmv2.Install{
					Remediation:     &helmv2.InstallRemediation{Retries: 3},
					CreateNamespace: false,
				},
				Upgrade:          &helmv2.Upgrade{Remediation: &helmv2.UpgradeRemediation{Retries: 3}},
				DriftDetection:   &helmv2.DriftDetection{Mode: helmv2.DriftDetectionEnabled},
				Values:           p.Values,
				TargetNamespace:  p.TargetNamespace,
				StorageNamespace: p.TargetNamespace,
			}
			return nil
		},
		DependsOn:      deps,
		DeletionPolicy: objectmanager.Delete,
		StatusFunc:     objflux.Status,
	})
	p.Cluster.AddObject(helmRelease)
}

// ConfigureRemoteMCPControllers installs only the controller on the platform cluster.
// The MCP must already expose the External Secrets APIs without a conversion webhook.
func ConfigureRemoteMCPControllers(values *apiextensionsv1.JSON, secret, namespace, hash string) (*apiextensionsv1.JSON, error) {
	if secret == "" || namespace == "" {
		return nil, fmt.Errorf("MCP credential and controller namespace must be set")
	}
	root, err := decodeRemoteValues(values)
	if err != nil {
		return nil, err
	}
	if err := setRemotePodValues(root, secret); err != nil {
		return nil, err
	}
	if err := disableLocalAPIServices(root); err != nil {
		return nil, err
	}
	if err := disableServiceAccountAutomount(root); err != nil {
		return nil, err
	}
	if err := setCredentialAnnotation(root, hash); err != nil {
		return nil, err
	}
	root["namespaceOverride"], _ = json.Marshal(namespace)
	out, err := json.Marshal(root)
	if err != nil {
		return nil, err
	}
	return &apiextensionsv1.JSON{Raw: out}, nil
}

func decodeValue(root map[string]json.RawMessage, key string, value any) error {
	if raw, ok := root[key]; ok {
		if err := json.Unmarshal(raw, value); err != nil {
			return fmt.Errorf("invalid %s: %w", key, err)
		}
	}
	return nil
}

func setRemotePodValues(root map[string]json.RawMessage, secret string) error {
	var volumes []corev1.Volume
	var mounts []corev1.VolumeMount
	var env []corev1.EnvVar
	for _, field := range []struct {
		name  string
		value any
	}{
		{"extraVolumes", &volumes}, {"extraVolumeMounts", &mounts}, {"extraEnv", &env},
	} {
		if err := decodeValue(root, field.name, field.value); err != nil {
			return err
		}
	}
	volumes = slices.DeleteFunc(volumes, func(v corev1.Volume) bool { return v.Name == remoteplacement.KubeconfigVolumeName })
	volumes = append(volumes, corev1.Volume{Name: remoteplacement.KubeconfigVolumeName, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret, Items: []corev1.KeyToPath{{Key: remoteplacement.KubeconfigSecretKey, Path: remoteplacement.KubeconfigSecretKey}}}}})
	mounts = slices.DeleteFunc(mounts, func(v corev1.VolumeMount) bool {
		return v.Name == remoteplacement.KubeconfigVolumeName || v.MountPath == remoteplacement.KubeconfigMountPath
	})
	mounts = append(mounts, corev1.VolumeMount{Name: remoteplacement.KubeconfigVolumeName, MountPath: remoteplacement.KubeconfigMountPath, ReadOnly: true})
	env = slices.DeleteFunc(env, func(v corev1.EnvVar) bool { return v.Name == "KUBECONFIG" })
	env = append(env, corev1.EnvVar{Name: "KUBECONFIG", Value: remoteplacement.KubeconfigFilePath})
	root["extraVolumes"], _ = json.Marshal(volumes)
	root["extraVolumeMounts"], _ = json.Marshal(mounts)
	root["extraEnv"], _ = json.Marshal(env)
	return nil
}

func disableLocalAPIServices(root map[string]json.RawMessage) error {
	root["installCRDs"] = json.RawMessage("false")
	for _, name := range []string{"rbac", "webhook", "certController"} {
		settings := map[string]json.RawMessage{}
		if err := decodeValue(root, name, &settings); err != nil {
			return err
		}
		if settings == nil {
			settings = map[string]json.RawMessage{}
		}
		settings["create"] = json.RawMessage("false")
		root[name], _ = json.Marshal(settings)
	}
	return nil
}

func disableServiceAccountAutomount(root map[string]json.RawMessage) error {
	serviceAccount := map[string]json.RawMessage{}
	if err := decodeValue(root, "serviceAccount", &serviceAccount); err != nil {
		return err
	}
	if serviceAccount == nil {
		serviceAccount = map[string]json.RawMessage{}
	}
	serviceAccount["automount"] = json.RawMessage("false")
	root["serviceAccount"], _ = json.Marshal(serviceAccount)
	return nil
}

func setCredentialAnnotation(root map[string]json.RawMessage, hash string) error {
	annotations := map[string]string{}
	if err := decodeValue(root, "podAnnotations", &annotations); err != nil {
		return err
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[remoteplacement.CredentialHashAnnotation] = hash
	root["podAnnotations"], _ = json.Marshal(annotations)
	return nil
}

func decodeRemoteValues(values *apiextensionsv1.JSON) (map[string]json.RawMessage, error) {
	root := map[string]json.RawMessage{}
	if values != nil && len(values.Raw) > 0 {
		if err := json.Unmarshal(values.Raw, &root); err != nil {
			return nil, err
		}
	}
	if root == nil {
		root = map[string]json.RawMessage{}
	}
	return root, nil
}
