package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// A service a restore's target runs, such as a database server, that every namespace's target profiles may name: its
// runtime, port, data volume, readiness check, generated credentials and the outputs the profile's bindings take from
// it. A RecoveryService is the same for one namespace.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=clusterrecoveryservices,singular=clusterrecoveryservice
type ClusterRecoveryService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The service: its runtime and arguments, port, data volume, readiness check, files, further containers, generated
	// credentials and certificates, and the outputs the profile's bindings take from it.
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

// A service a restore's target runs in this namespace, such as a database server: its runtime, port, data volume,
// readiness check, files, further containers, generated credentials and certificates, and the outputs the profile's
// bindings take from it.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=recoveryservices,singular=recoveryservice
type RecoveryService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The service: its runtime and arguments, port, data volume, readiness check, files, further containers, generated
	// credentials and certificates, and the outputs the profile's bindings take from it.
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
// +kubebuilder:validation:XValidation:rule=`!has(self.env) || self.env.all(n, self.env[n].matches('^([^$]|\\$[^(]|\\$\\((' + 'credentials\\.[a-z][a-zA-Z0-9]*(\\.(crt|key))?' + ')\\))*\\$?$'))`,message=`A variable's value references only $(credentials.<name>) of the service's credentials or certificates; the coordinator checks that each is declared.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, o.matches('^[A-Za-z][A-Za-z0-9_-]*$') && has(self.outputs[o].value) != has(self.outputs[o].binding))`,message=`An output is named like a binding and is either a value or a binding.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].binding) || self.outputs[o].binding.all(k, k != '.' && k != '..' && k.matches('^[-._a-zA-Z0-9]+$')))`,message=`A binding output's key names a file.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].value) || self.outputs[o].value.matches('^([^$]|\\$[^(]|\\$\\((' + 'service\\.host|' + 'credentials\\.[a-z][a-zA-Z0-9]*(\\.(crt|key))?' + ')\\))*\\$?$'))`,message=`An output references only $(service.host) and $(credentials.<name>) of the service's credentials or certificates; the coordinator checks that each is declared.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].binding) || self.outputs[o].binding.all(k, self.outputs[o].binding[k].matches('^([^$]|\\$[^(]|\\$\\((' + 'service\\.host|' + 'credentials\\.[a-z][a-zA-Z0-9]*(\\.(crt|key))?' + ')\\))*\\$?$')))`,message=`An output references only $(service.host) and $(credentials.<name>) of the service's credentials or certificates; the coordinator checks that each is declared.`
// +kubebuilder:validation:XValidation:rule=`!has(self.args) || self.args.all(a, !a.contains('$('))`,message=`An argument is literal text; the API server would expand $(...) from the environment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.files) || self.files.all(f, f.path != self.dataPath && !f.path.split('/').exists(s, s == '.' || s == '..') && (!has(self.writablePaths) || !(f.path in self.writablePaths)))`,message=`A file directory is a path of its own besides the data and writable paths, with no . or .. segment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.files) || self.files.all(f, f.credentials.items.map(k, k).all(k, k != '.' && k != '..' && k.matches('^[-._a-zA-Z0-9]+$')))`,message=`A file's key names a file.`
// +kubebuilder:validation:XValidation:rule=`!has(self.files) || self.files.all(f, f.credentials.items.all(k, f.credentials.items[k].matches('^([^$]|\\$[^(]|\\$\\((' + 'service\\.host|' + 'credentials\\.[a-z][a-zA-Z0-9]*(\\.(crt|key))?' + ')\\))*\\$?$')))`,message=`A credential file references only $(service.host) and $(credentials.<name>) of the service's credentials or certificates; the coordinator checks that each is declared.`
// +kubebuilder:validation:XValidation:rule=`!has(self.certificates) || !has(self.credentials) || self.certificates.all(c, !(c in self.credentials))`,message=`A certificate is named apart from the credentials.`
// +kubebuilder:validation:XValidation:rule=`!has(self.containers) || self.containers.all(c, c.name != 'service' && (!has(c.args) || c.args.all(a, !a.contains('$('))))`,message=`A further container is not named service, and its arguments are literal text.`
// +kubebuilder:validation:XValidation:rule=`!has(self.containers) || self.containers.all(c, !has(c.writablePaths) || c.writablePaths.all(p, p != self.dataPath && !p.split('/').exists(s, s == '.' || s == '..')))`,message=`A further container's writable path is a directory of its own besides the data path, with no . or .. segment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.containers) || self.containers.all(c, !has(c.env) || c.env.all(n, n != 'PATH' && !n.startsWith('YOINK_') && n.matches('^[A-Za-z_][A-Za-z0-9_]*$') && c.env[n].matches('^([^$]|\\$[^(]|\\$\\((' + 'credentials\\.[a-z][a-zA-Z0-9]*(\\.(crt|key))?' + ')\\))*\\$?$')))`,message=`A further container's variable is named like an environment variable and references only $(credentials.<name>) of the service's credentials or certificates; the coordinator checks that each is declared.`
type ClusterRecoveryServiceSpec struct {
	// The arguments of the runtime image's own entrypoint, the server's command line.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Args []Argument `json:"args,omitempty"`
	// Certificates generated per Restore: for each name an ECDSA P-256 key and a self-signed certificate of the
	// service's host, its own trust anchor, referenced as $(credentials.<name>.crt) and $(credentials.<name>.key).
	// +kubebuilder:validation:MaxItems=4
	// +listType=set
	// +optional
	Certificates []ClusterRecoveryServiceCredential `json:"certificates,omitempty"`
	// Further containers of the service's Pod, each in its own runtime's image, such as the store an API server keeps
	// its data in: they reach the server and one another on localhost alone, and they mount the data volume and the
	// file directories as the server does. The Pod is ready when the server is.
	// +kubebuilder:validation:MaxItems=4
	// +listType=map
	// +listMapKey=name
	// +optional
	Containers []ClusterRecoveryServiceContainer `json:"containers,omitempty"`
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
	// Directories of read-only files rendered from the service's generated credentials and certificates and its host,
	// which the kubelet mounts into the Pod. The files of a ConfigMap, a Secret or the prepared secrets belong to one
	// namespace, and only a RecoveryService of that namespace declares them.
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=path
	// +optional
	Files []ClusterRecoveryServiceFile `json:"files,omitempty"`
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
	// How the coordinator knows the service serves.
	// +required
	Readiness ClusterRecoveryServiceReadiness `json:"readiness"`
	// The container's size, as the coordinator runs it in the DataSet's namespace: requests of cpu and memory and a
	// limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply.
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
// ClusterRecoveryServiceContainer is a further container of a ClusterRecoveryService's Pod.
type ClusterRecoveryServiceContainer struct {
	// The arguments of the runtime image's own entrypoint.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Args []Argument `json:"args,omitempty"`
	// The container's environment; a value may reference $(credentials.<name>).
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Env map[string]StringUpTo512 `json:"env,omitempty"`
	// The container's name; service is the server's own.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name,omitempty"`
	// The container's size: requests of cpu and memory and a limit of memory, all required, and an optional limit of
	// cpu. Without it, the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose pinned image the container runs, with the image's own entrypoint.
	// +required
	RuntimeRef ClusterRecoveryServiceRuntimeRef `json:"runtimeRef"`
	// Directories besides dataPath that the container writes, each an empty directory of its own.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ClusterRecoveryServiceWritablePath `json:"writablePaths,omitempty"`
}

// ---
// ClusterRecoveryServiceFile is a directory of a ClusterRecoveryService's files, rendered from its credentials.
type ClusterRecoveryServiceFile struct {
	// Files made from the service's generated credentials: each item a file of path, its text a template that may
	// reference $(credentials.<name>), a certificate's $(credentials.<name>.crt) and $(credentials.<name>.key), and
	// $(service.host).
	// +required
	Credentials RecoveryServiceFileCredentials `json:"credentials"`
	// The absolute directory the files appear in.
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._-]+)+$`
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Path string `json:"path,omitempty"`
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
	// A binding output: each key a step receives and its value.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Binding map[string]StringUpTo512 `json:"binding,omitempty"`
	// A value output, the scalar $(target.<binding>).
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
	// ClusterBackupRuntime, the one kind a ClusterRecoveryService runs.
	// +kubebuilder:validation:Enum="ClusterBackupRuntime"
	// +required
	Kind string `json:"kind,omitempty"`
	// The runtime's name.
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
// +kubebuilder:validation:XValidation:rule=`!has(self.env) || self.env.all(n, self.env[n].matches('^([^$]|\\$[^(]|\\$\\((' + 'credentials\\.[a-z][a-zA-Z0-9]*(\\.(crt|key))?' + ')\\))*\\$?$'))`,message=`A variable's value references only $(credentials.<name>) of the service's credentials or certificates; the coordinator checks that each is declared.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, o.matches('^[A-Za-z][A-Za-z0-9_-]*$') && has(self.outputs[o].value) != has(self.outputs[o].binding))`,message=`An output is named like a binding and is either a value or a binding.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].binding) || self.outputs[o].binding.all(k, k != '.' && k != '..' && k.matches('^[-._a-zA-Z0-9]+$')))`,message=`A binding output's key names a file.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].value) || self.outputs[o].value.matches('^([^$]|\\$[^(]|\\$\\((' + 'service\\.host|' + 'credentials\\.[a-z][a-zA-Z0-9]*(\\.(crt|key))?' + ')\\))*\\$?$'))`,message=`An output references only $(service.host) and $(credentials.<name>) of the service's credentials or certificates; the coordinator checks that each is declared.`
// +kubebuilder:validation:XValidation:rule=`!has(self.outputs) || self.outputs.all(o, !has(self.outputs[o].binding) || self.outputs[o].binding.all(k, self.outputs[o].binding[k].matches('^([^$]|\\$[^(]|\\$\\((' + 'service\\.host|' + 'credentials\\.[a-z][a-zA-Z0-9]*(\\.(crt|key))?' + ')\\))*\\$?$')))`,message=`An output references only $(service.host) and $(credentials.<name>) of the service's credentials or certificates; the coordinator checks that each is declared.`
// +kubebuilder:validation:XValidation:rule=`!has(self.args) || self.args.all(a, !a.contains('$('))`,message=`An argument is literal text; the API server would expand $(...) from the environment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.files) || self.files.all(f, f.path != self.dataPath && !f.path.split('/').exists(s, s == '.' || s == '..') && (!has(self.writablePaths) || !(f.path in self.writablePaths)))`,message=`A file directory is a path of its own besides the data and writable paths, with no . or .. segment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.files) || self.files.all(f, (has(f.configMap) ? 1 : 0) + (has(f.secret) ? 1 : 0) + (has(f.prepared) ? 1 : 0) + (has(f.credentials) ? 1 : 0) == 1)`,message=`A file directory comes from one ConfigMap, one Secret, the Restore's prepared secrets or the service's credentials.`
// +kubebuilder:validation:XValidation:rule=`!has(self.files) || self.files.all(f, (has(f.configMap) ? f.configMap.keys : has(f.secret) ? f.secret.keys : has(f.prepared) ? f.prepared.keys : f.credentials.items.map(k, k)).all(k, k != '.' && k != '..' && k.matches('^[-._a-zA-Z0-9]+$')))`,message=`A file's key names a file.`
// +kubebuilder:validation:XValidation:rule=`!has(self.files) || self.files.all(f, !has(f.credentials) || f.credentials.items.all(k, f.credentials.items[k].matches('^([^$]|\\$[^(]|\\$\\((' + 'service\\.host|' + 'credentials\\.[a-z][a-zA-Z0-9]*(\\.(crt|key))?' + ')\\))*\\$?$')))`,message=`A credential file references only $(service.host) and $(credentials.<name>) of the service's credentials or certificates; the coordinator checks that each is declared.`
// +kubebuilder:validation:XValidation:rule=`!has(self.certificates) || !has(self.credentials) || self.certificates.all(c, !(c in self.credentials))`,message=`A certificate is named apart from the credentials.`
// +kubebuilder:validation:XValidation:rule=`!has(self.containers) || self.containers.all(c, c.name != 'service' && (!has(c.args) || c.args.all(a, !a.contains('$('))))`,message=`A further container is not named service, and its arguments are literal text.`
// +kubebuilder:validation:XValidation:rule=`!has(self.containers) || self.containers.all(c, !has(c.writablePaths) || c.writablePaths.all(p, p != self.dataPath && !p.split('/').exists(s, s == '.' || s == '..')))`,message=`A further container's writable path is a directory of its own besides the data path, with no . or .. segment.`
// +kubebuilder:validation:XValidation:rule=`!has(self.containers) || self.containers.all(c, !has(c.env) || c.env.all(n, n != 'PATH' && !n.startsWith('YOINK_') && n.matches('^[A-Za-z_][A-Za-z0-9_]*$') && c.env[n].matches('^([^$]|\\$[^(]|\\$\\((' + 'credentials\\.[a-z][a-zA-Z0-9]*(\\.(crt|key))?' + ')\\))*\\$?$')))`,message=`A further container's variable is named like an environment variable and references only $(credentials.<name>) of the service's credentials or certificates; the coordinator checks that each is declared.`
type RecoveryServiceSpec struct {
	// The arguments of the runtime image's own entrypoint, the server's command line.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Args []Argument `json:"args,omitempty"`
	// Certificates generated per Restore: for each name an ECDSA P-256 key and a self-signed certificate of the
	// service's host, its own trust anchor, referenced as $(credentials.<name>.crt) and $(credentials.<name>.key).
	// +kubebuilder:validation:MaxItems=4
	// +listType=set
	// +optional
	Certificates []ClusterRecoveryServiceCredential `json:"certificates,omitempty"`
	// Further containers of the service's Pod, each in the image of its own runtime: they share the Pod's network, so
	// they reach the server and one another on localhost alone, and they mount the data volume and the file
	// directories as the server does. The Pod is ready when the server is.
	// +kubebuilder:validation:MaxItems=4
	// +listType=map
	// +listMapKey=name
	// +optional
	Containers []RecoveryServiceContainer `json:"containers,omitempty"`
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
	// How the coordinator knows the service serves.
	// +required
	Readiness ClusterRecoveryServiceReadiness `json:"readiness"`
	// The container's size, as the coordinator runs it in the DataSet's namespace: requests of cpu and memory and a
	// limit of memory, all required, and an optional limit of cpu. Without it, the coordinator's defaults apply.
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
// RecoveryServiceContainer is a further container of a RecoveryService's Pod.
type RecoveryServiceContainer struct {
	// The arguments of the runtime image's own entrypoint.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Args []Argument `json:"args,omitempty"`
	// The container's environment; a value may reference $(credentials.<name>).
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Env map[string]StringUpTo512 `json:"env,omitempty"`
	// The container's name; service is the server's own.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name,omitempty"`
	// The container's size: requests of cpu and memory and a limit of memory, all required, and an optional limit of
	// cpu. Without it, the coordinator's defaults apply.
	// +optional
	Resources *ProcedureStepResources `json:"resources,omitempty"`
	// The runtime whose pinned image the container runs, with the image's own entrypoint.
	// +required
	RuntimeRef RecoveryServiceRuntimeRef `json:"runtimeRef"`
	// Directories besides dataPath that the container writes, each an empty directory of its own.
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	// +optional
	WritablePaths []ClusterRecoveryServiceWritablePath `json:"writablePaths,omitempty"`
}

// ---
// RecoveryServiceFile is a part of the RecoveryService schema.
type RecoveryServiceFile struct {
	// The ConfigMap of this namespace the files come from.
	// +optional
	ConfigMap *RecoveryServiceFileConfigMap `json:"configMap,omitempty"`
	// Files made from the service's generated credentials: each item a file of path, its text a template that may
	// reference $(credentials.<name>), a certificate's $(credentials.<name>.crt) and $(credentials.<name>.key), and
	// $(service.host).
	// +optional
	Credentials *RecoveryServiceFileCredentials `json:"credentials,omitempty"`
	// The absolute directory the files appear in.
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._-]+)+$`
	// +kubebuilder:validation:MaxLength=1024
	// +required
	Path string `json:"path,omitempty"`
	// The secret outputs of the procedure's prepare steps the files come from.
	// +optional
	Prepared *RecoveryServiceFilePrepared `json:"prepared,omitempty"`
	// The Secret of this namespace the files come from.
	// +optional
	Secret *RecoveryServiceFileConfigMap `json:"secret,omitempty"`
}

// ---
// RecoveryServiceFileCredentials are files made from a service's generated credentials.
type RecoveryServiceFileCredentials struct {
	// Each file's name and its template.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=8
	// +required
	Items map[string]StringUpTo4096 `json:"items,omitempty"`
}

// ---
// StringUpTo4096 is a string of at most 4096 characters.
// +kubebuilder:validation:MaxLength=4096
type StringUpTo4096 string

// ---
// RecoveryServiceFileConfigMap is a part of the RecoveryService schema.
type RecoveryServiceFileConfigMap struct {
	// The keys that become files, each named after its key.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=set
	// +required
	Keys []RecoveryServiceFileConfigMapKey `json:"keys,omitempty"`
	// The object's name.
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
	// The prepare steps' secret outputs that become files, each named after its output.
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
	// ClusterBackupRuntime, or BackupRuntime, a runtime of the service's namespace.
	// +kubebuilder:validation:Enum="ClusterBackupRuntime";"BackupRuntime"
	// +required
	Kind string `json:"kind,omitempty"`
	// The runtime's name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &ClusterRecoveryService{}, &ClusterRecoveryServiceList{}, &RecoveryService{}, &RecoveryServiceList{})
}
