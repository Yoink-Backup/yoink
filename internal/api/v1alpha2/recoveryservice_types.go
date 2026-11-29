package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// ClusterRecoveryService is a part of the ClusterRecoveryService schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=clusterrecoveryservices,singular=clusterrecoveryservice
type ClusterRecoveryService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec ClusterRecoveryServiceSpec `json:"spec"`
}

// ClusterRecoveryServiceList is a list of ClusterRecoveryService objects.
//
// +kubebuilder:object:root=true
type ClusterRecoveryServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []ClusterRecoveryService `json:"items"`
}

// ---
// RecoveryService is a part of the RecoveryService schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=recoveryservices,singular=recoveryservice
type RecoveryService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec RecoveryServiceSpec `json:"spec"`
}

// RecoveryServiceList is a list of RecoveryService objects.
//
// +kubebuilder:object:root=true
type RecoveryServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []RecoveryService `json:"items"`
}

// ---
// ClusterRecoveryServiceSpec is a part of the ClusterRecoveryService schema.
// +kubebuilder:validation:XValidation:rule=`!self.dataPath.split('/').exists(s, s == '.' || s == '..')`,message=`The data path names no . or .. segment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.storage) || (isQuantity(self.storage) && quantity(self.storage).isGreaterThan(quantity('0')))`,message=`The volume's size is a positive quantity.`
// +kubebuilder:validation:XValidation:rule=`!has(self.writablePaths) || self.writablePaths.all(p, p != self.dataPath && !p.split('/').exists(s, s == '.' || s == '..'))`,message=`A writable path is a directory of its own besides the data path, with no . or .. segment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.env) || self.env.all(n, n != 'PATH' && !n.startsWith('YOINK_') && n.matches('^[A-Za-z_][A-Za-z0-9_]*$'))`,message=`A variable is named like an environment variable, and PATH and YOINK_* belong to the platform.`
// +kubebuilder:validation:XValidation:rule=`!has(self.env) || self.env.all(n, self.env[n].matches('^([^$]|\\$[^(]|\\$\\((' + (has(self.credentials) && size(self.credentials) > 0 ? 'credentials\\.(' + self.credentials.join('|') + ')' : '[^\\s\\S]') + ')\\))*\\$?$'))`,message=`A variable's value references only $(credentials.<name>) of a declared credential.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, o.matches('^[A-Za-z][A-Za-z0-9_-]*$') && has(self.outputs[o].value) != has(self.outputs[o].binding))`,message=`An output is named like a binding and is either a value or a binding.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].binding) || self.outputs[o].binding.all(k, k != '.' && k != '..' && k.matches('^[-._a-zA-Z0-9]+$')))`,message=`A binding output's key names a file.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].value) || self.outputs[o].value.matches('^([^$]|\\$[^(]|\\$\\((' + 'service\\.host|' + (has(self.credentials) && size(self.credentials) > 0 ? 'credentials\\.(' + self.credentials.join('|') + ')' : '[^\\s\\S]') + ')\\))*\\$?$'))`,message=`An output references only $(service.host) and $(credentials.<name>) of a declared credential.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].binding) || self.outputs[o].binding.all(k, self.outputs[o].binding[k].matches('^([^$]|\\$[^(]|\\$\\((' + 'service\\.host|' + (has(self.credentials) && size(self.credentials) > 0 ? 'credentials\\.(' + self.credentials.join('|') + ')' : '[^\\s\\S]') + ')\\))*\\$?$')))`,message=`An output references only $(service.host) and $(credentials.<name>) of a declared credential.`
type ClusterRecoveryServiceSpec struct {
	// Credentials generated at random per Restore, referenced as $(credentials.<name>).
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	Credentials []ClusterRecoveryServiceCredential `json:"credentials,omitempty"`
	// The absolute mount path of the request-scoped volume.
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._-]+)+$`
	// +kubebuilder:validation:MaxLength=1024
	// +required
	DataPath string `json:"dataPath,omitempty"`
	// The service's environment; a value may reference $(credentials.<name>).
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Env map[string]StringUpTo512 `json:"env,omitempty"`
	// What the profile's bindings take from the service: a value, the scalar $(target.<binding>), or a binding, the
	// keys a step receives through its ClusterBindingFormat. Either may reference $(service.host) and
	// $(credentials.<name>).
	// +kubebuilder:validation:MaxProperties=8
	// +optional
	Outputs map[string]ClusterRecoveryServiceOutputsValue `json:"outputs,omitempty"`
	// The port the service listens on and its Service exposes.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +required
	Port int `json:"port,omitempty"`
	// +required
	Readiness ClusterRecoveryServiceReadiness `json:"readiness"`
	// The container's size, as the coordinator runs it in the DataSet's namespace: limits of cpu and memory, both
	// required, and optional requests within them. Without it, the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose pinned image the service runs, with the image's own entrypoint.
	// +required
	RuntimeRef ClusterRecoveryServiceRuntimeRef `json:"runtimeRef"`
	// The size of the service's request-scoped volume, such as 120Gi; without it, the coordinator's run volume size
	// applies.
	// +kubebuilder:validation:MaxLength=32
	// +optional
	Storage string `json:"storage,omitempty"`
	// Directories besides dataPath that the server writes, such as its socket directory and temporary files: each is
	// an empty directory of its own, and the rest of the server's file system is read-only.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ClusterRecoveryServiceWritablePath `json:"writablePaths,omitempty"`
}

// ---
// ClusterRecoveryServiceCredential is a part of the ClusterRecoveryService schema.
// +kubebuilder:validation:Pattern=`^[a-z][a-zA-Z0-9]*$`
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=32
type ClusterRecoveryServiceCredential string

// ---
// StringUpTo512 is a part of the ClusterRecoveryService schema.
// +kubebuilder:validation:MaxLength=512
type StringUpTo512 string

// ---
// ClusterRecoveryServiceOutputsValue is a part of the ClusterRecoveryService schema.
type ClusterRecoveryServiceOutputsValue struct {
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Binding map[string]StringUpTo512 `json:"binding,omitempty"`
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Value string `json:"value,omitempty"`
}

// ---
// ClusterRecoveryServiceReadiness is a part of the ClusterRecoveryService schema.
type ClusterRecoveryServiceReadiness struct {
	// The command, run in the service's container, that succeeds once it serves.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +required
	Exec []Argument `json:"exec,omitempty"`
	// How long the service may take to become ready.
	// +kubebuilder:validation:Pattern=`^([0-9]+(s|m|h))+$`
	// +kubebuilder:validation:MaxLength=32
	// +required
	Timeout string `json:"timeout,omitempty"`
}

// ---
// Argument is a part of the ClusterRecoveryService schema.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=1024
type Argument string

// The runtime whose pinned image the service runs, with the image's own entrypoint.
type ClusterRecoveryServiceRuntimeRef struct {
	// +kubebuilder:validation:Enum="ClusterBackupRuntime"
	// +required
	Kind string `json:"kind,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// ClusterRecoveryServiceWritablePath is a part of the ClusterRecoveryService schema.
// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._-]+)+$`
// +kubebuilder:validation:MaxLength=1024
type ClusterRecoveryServiceWritablePath string

// ---
// RecoveryServiceSpec is a part of the RecoveryService schema.
// +kubebuilder:validation:XValidation:rule=`!self.dataPath.split('/').exists(s, s == '.' || s == '..')`,message=`The data path names no . or .. segment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.storage) || (isQuantity(self.storage) && quantity(self.storage).isGreaterThan(quantity('0')))`,message=`The volume's size is a positive quantity.`
// +kubebuilder:validation:XValidation:rule=`!has(self.writablePaths) || self.writablePaths.all(p, p != self.dataPath && !p.split('/').exists(s, s == '.' || s == '..'))`,message=`A writable path is a directory of its own besides the data path, with no . or .. segment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.env) || self.env.all(n, n != 'PATH' && !n.startsWith('YOINK_') && n.matches('^[A-Za-z_][A-Za-z0-9_]*$'))`,message=`A variable is named like an environment variable, and PATH and YOINK_* belong to the platform.`
// +kubebuilder:validation:XValidation:rule=`!has(self.env) || self.env.all(n, self.env[n].matches('^([^$]|\\$[^(]|\\$\\((' + (has(self.credentials) && size(self.credentials) > 0 ? 'credentials\\.(' + self.credentials.join('|') + ')' : '[^\\s\\S]') + ')\\))*\\$?$'))`,message=`A variable's value references only $(credentials.<name>) of a declared credential.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, o.matches('^[A-Za-z][A-Za-z0-9_-]*$') && has(self.outputs[o].value) != has(self.outputs[o].binding))`,message=`An output is named like a binding and is either a value or a binding.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].binding) || self.outputs[o].binding.all(k, k != '.' && k != '..' && k.matches('^[-._a-zA-Z0-9]+$')))`,message=`A binding output's key names a file.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].value) || self.outputs[o].value.matches('^([^$]|\\$[^(]|\\$\\((' + 'service\\.host|' + (has(self.credentials) && size(self.credentials) > 0 ? 'credentials\\.(' + self.credentials.join('|') + ')' : '[^\\s\\S]') + ')\\))*\\$?$'))`,message=`An output references only $(service.host) and $(credentials.<name>) of a declared credential.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].binding) || self.outputs[o].binding.all(k, self.outputs[o].binding[k].matches('^([^$]|\\$[^(]|\\$\\((' + 'service\\.host|' + (has(self.credentials) && size(self.credentials) > 0 ? 'credentials\\.(' + self.credentials.join('|') + ')' : '[^\\s\\S]') + ')\\))*\\$?$')))`,message=`An output references only $(service.host) and $(credentials.<name>) of a declared credential.`
// +kubebuilder:validation:XValidation:rule=`!has(self.args) || self.args.all(a, !a.contains('$('))`,message=`An argument is literal text; the API server would expand $(...) from the environment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.files) || self.files.all(f, f.path != self.dataPath && !f.path.split('/').exists(s, s == '.' || s == '..') && (!has(self.writablePaths) || !(f.path in self.writablePaths)))`,message=`A file directory is a path of its own besides the data and writable paths, with no . or .. segment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.files) || self.files.all(f, (has(f.configMap) ? 1 : 0) + (has(f.secret) ? 1 : 0) + (has(f.prepared) ? 1 : 0) == 1)`,message=`A file directory comes from one ConfigMap, one Secret or the Restore's prepared secrets.`
// +kubebuilder:validation:XValidation:rule=`!has(self.files) || self.files.all(f, (has(f.configMap) ? f.configMap.keys : has(f.secret) ? f.secret.keys : f.prepared.keys).all(k, k != '.' && k != '..'))`,message=`A file's key names a file.`
type RecoveryServiceSpec struct {
	// The arguments of the runtime image's own entrypoint, the server's command line.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Args []Argument `json:"args,omitempty"`
	// Credentials generated at random per Restore, referenced as $(credentials.<name>).
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	Credentials []ClusterRecoveryServiceCredential `json:"credentials,omitempty"`
	// The absolute mount path of the request-scoped volume.
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._-]+)+$`
	// +kubebuilder:validation:MaxLength=1024
	// +required
	DataPath string `json:"dataPath,omitempty"`
	// The service's environment; a value may reference $(credentials.<name>).
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Env map[string]StringUpTo512 `json:"env,omitempty"`
	// Directories of read-only files from a ConfigMap or Secret of this namespace, or from the secret outputs of the
	// procedure's prepare steps (prepared), which exist only while the Restore's target does: each listed key is a
	// file of path. The coordinator never reads them; only the target's Pod mounts them.
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=path
	// +optional
	Files []RecoveryServiceFile `json:"files,omitempty"`
	// What the profile's bindings take from the service: a value, the scalar $(target.<binding>), or a binding, the
	// keys a step receives through its ClusterBindingFormat. Either may reference $(service.host) and
	// $(credentials.<name>).
	// +kubebuilder:validation:MaxProperties=8
	// +optional
	Outputs map[string]ClusterRecoveryServiceOutputsValue `json:"outputs,omitempty"`
	// The port the service listens on and its Service exposes.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +required
	Port int `json:"port,omitempty"`
	// +required
	Readiness ClusterRecoveryServiceReadiness `json:"readiness"`
	// The container's size, as the coordinator runs it in the DataSet's namespace: limits of cpu and memory, both
	// required, and optional requests within them. Without it, the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose pinned image the service runs, with the image's own entrypoint.
	// +required
	RuntimeRef RecoveryServiceRuntimeRef `json:"runtimeRef"`
	// The size of the service's request-scoped volume, such as 120Gi; without it, the coordinator's run volume size
	// applies.
	// +kubebuilder:validation:MaxLength=32
	// +optional
	Storage string `json:"storage,omitempty"`
	// Directories besides dataPath that the server writes, such as its socket directory and temporary files: each is
	// an empty directory of its own, and the rest of the server's file system is read-only.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ClusterRecoveryServiceWritablePath `json:"writablePaths,omitempty"`
}

// ---
// RecoveryServiceFile is a part of the RecoveryService schema.
type RecoveryServiceFile struct {
	// +optional
	ConfigMap *RecoveryServiceFileConfigMap `json:"configMap,omitempty"`
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._-]+)+$`
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Path string `json:"path,omitempty"`
	// +optional
	Prepared *RecoveryServiceFilePrepared `json:"prepared,omitempty"`
	// +optional
	Secret *RecoveryServiceFileConfigMap `json:"secret,omitempty"`
}

// ---
// RecoveryServiceFileConfigMap is a part of the RecoveryService schema.
type RecoveryServiceFileConfigMap struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=set
	// +required
	Keys []RecoveryServiceFileConfigMapKey `json:"keys,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// RecoveryServiceFileConfigMapKey is a part of the RecoveryService schema.
// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
// +kubebuilder:validation:MaxLength=253
type RecoveryServiceFileConfigMapKey string

// ---
// RecoveryServiceFilePrepared is a part of the RecoveryService schema.
type RecoveryServiceFilePrepared struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=set
	// +required
	Keys []RecoveryServiceFilePreparedKey `json:"keys,omitempty"`
}

// ---
// RecoveryServiceFilePreparedKey is a part of the RecoveryService schema.
// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*$`
// +kubebuilder:validation:MaxLength=128
type RecoveryServiceFilePreparedKey string

// The runtime whose pinned image the service runs, with the image's own entrypoint.
type RecoveryServiceRuntimeRef struct {
	// +kubebuilder:validation:Enum="ClusterBackupRuntime";"BackupRuntime"
	// +required
	Kind string `json:"kind,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &ClusterRecoveryService{}, &ClusterRecoveryServiceList{}, &RecoveryService{}, &RecoveryServiceList{})
}
