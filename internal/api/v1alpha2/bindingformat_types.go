package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// How a procedure step receives a binding's granted credential: the environment variables each granted key becomes and
// where its files, token and volume appear. A procedure's binding names a format (configRef) beside its grant.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=clusterbindingformats,singular=clusterbindingformat
type ClusterBindingFormat struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Where a step receives the granted credential: the environment variable of each granted key and the paths of
	// its files, token and volume.
	// +required
	Spec ClusterBindingFormatSpec `json:"spec"`
}

// ClusterBindingFormatList is a list of ClusterBindingFormat objects.
//
// +kubebuilder:object:root=true
type ClusterBindingFormatList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []ClusterBindingFormat `json:"items"`
}

// ---
// ClusterBindingFormatSpec is a part of the ClusterBindingFormat schema.
// +kubebuilder:validation:XValidation:rule=`!has(self.env) || self.env.all(n, n != 'PATH' && !n.startsWith('YOINK_') && n.matches('^[A-Za-z_][A-Za-z0-9_]*$'))`,message=`A variable is named like an environment variable, and PATH and YOINK_* belong to the step runner.`
// +kubebuilder:validation:XValidation:rule=`!has(self.filePaths) || self.filePaths.all(g, !(self.filePaths[g].split('/').exists(s, s == '.' || s == '..') || [self.filePaths[g]].exists(p, ['/point', '/work', '/tmp', '/tools', '/yoink', '/run/yoink', '/bindings'].exists(r, p == r || p.startsWith(r + '/')))))`,message=`A path is a directory of its own, outside the step runner's /point, /work, /tmp, /tools, /yoink, /run/yoink and /bindings.`
// +kubebuilder:validation:XValidation:rule=`!has(self.tokenPath) || !(self.tokenPath.split('/').exists(s, s == '.' || s == '..') || [self.tokenPath].exists(p, ['/point', '/work', '/tmp', '/tools', '/yoink', '/run/yoink', '/bindings'].exists(r, p == r || p.startsWith(r + '/'))))`,message=`The token's directory is a directory of its own, outside the step runner's directories.`
// +kubebuilder:validation:XValidation:rule=`!has(self.volumePath) || !(self.volumePath.split('/').exists(s, s == '.' || s == '..') || [self.volumePath].exists(p, ['/point', '/work', '/tmp', '/tools', '/yoink', '/run/yoink', '/bindings'].exists(r, p == r || p.startsWith(r + '/'))))`,message=`The volume's directory is a directory of its own, outside the step runner's directories.`
type ClusterBindingFormatSpec struct {
	// What the format gives a step, for people.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Description string `json:"description,omitempty"`
	// Each environment variable of the step and the granted key it reads.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Env map[string]KeyName `json:"env,omitempty"`
	// Where each granted file group appears; by default /bindings/<binding>.files/<group>.
	// +kubebuilder:validation:MaxProperties=8
	// +optional
	FilePaths map[string]ClusterBindingFormatFilePathsValue `json:"filePaths,omitempty"`
	// The directory of the granted token, the file token; by default /bindings/<binding>.token.
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._-]+)+$`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	TokenPath string `json:"tokenPath,omitempty"`
	// Where the frozen copy of the granted claim appears, read-only; by default /bindings/<binding>.volume.
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._-]+)+$`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	VolumePath string `json:"volumePath,omitempty"`
}

// ---
// ClusterBindingFormatFilePathsValue is a part of the ClusterBindingFormat schema.
// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._-]+)+$`
// +kubebuilder:validation:MaxLength=512
type ClusterBindingFormatFilePathsValue string

func init() {
	knownTypes = append(knownTypes, &ClusterBindingFormat{}, &ClusterBindingFormatList{})
}
