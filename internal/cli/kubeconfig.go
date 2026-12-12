package cli

import (
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// KubeConfig holds kubeconfig-related options for swiftctl.
type KubeConfig struct {
	Kubeconfig string
	Context    string
}

// clientConfig loads with kubectl's precedence: explicit path > KUBECONFIG env
// > default locations.
func (k *KubeConfig) clientConfig() clientcmd.ClientConfig {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if k.Kubeconfig != "" {
		loadingRules.ExplicitPath = k.Kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if k.Context != "" {
		overrides.CurrentContext = k.Context
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides)
}

// ToRESTConfig returns a rest.Config from the given options.
func (k *KubeConfig) ToRESTConfig() (*rest.Config, error) {
	return k.clientConfig().ClientConfig()
}

// Namespace returns the namespace of the selected context, or "default" when
// the context sets none.
func (k *KubeConfig) Namespace() (string, error) {
	ns, _, err := k.clientConfig().Namespace()
	return ns, err
}

// ResolveKubeconfig returns the effective kubeconfig path for display.
func (k *KubeConfig) ResolveKubeconfig() string {
	if k.Kubeconfig != "" {
		return k.Kubeconfig
	}
	return clientcmd.RecommendedHomeFile
}
