package v1alpha2

// ---
// Compression is how the seal compresses a point's chunks before it encrypts them: zstd at a level of zstd's own
// scale, or none. Procedures never compress what they capture: the seal compresses each chunk, after it found the
// chunks a data set's points share, which a compressed capture would hide.
// +kubebuilder:validation:XValidation:rule=`self.algorithm == 'zstd' ? has(self.level) : !has(self.level)`,message=`zstd takes a level from 1 to 22, none takes no level.`
type Compression struct {
	// none, or zstd.
	// +kubebuilder:validation:Enum="none";"zstd"
	// +required
	Algorithm string `json:"algorithm,omitempty"`
	// zstd's level, 1 to 22; 3 when unset. none takes none.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=22
	// +optional
	Level int32 `json:"level,omitempty"`
}

// ---
// BackupTierCompression is a tier's compression: its default and the range a DataSet or a procedure may choose from.
// A choice outside the range takes the tier's default algorithm, a level outside it the nearest level within it.
// +kubebuilder:validation:XValidation:rule=`!has(self.algorithms) || self.default.algorithm in self.algorithms`,message=`The default's algorithm must be allowed.`
// +kubebuilder:validation:XValidation:rule=`!has(self.minLevel) || !has(self.maxLevel) || self.minLevel <= self.maxLevel`,message=`minLevel must not exceed maxLevel.`
// +kubebuilder:validation:XValidation:rule=`self.default.algorithm != 'zstd' || ((!has(self.minLevel) || self.default.level >= self.minLevel) && (!has(self.maxLevel) || self.default.level <= self.maxLevel))`,message=`The default's level must lie within minLevel and maxLevel.`
type BackupTierCompression struct {
	// The compression of a DataSet that chooses none.
	// +required
	Default Compression `json:"default"`
	// The algorithms a DataSet or a procedure may choose; the default's alone when unset.
	// +kubebuilder:validation:MaxItems=2
	// +listType=set
	// +optional
	Algorithms []CompressionAlgorithm `json:"algorithms,omitempty"`
	// The lowest zstd level a DataSet or a procedure may choose; 1 when unset.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=22
	// +optional
	MinLevel int32 `json:"minLevel,omitempty"`
	// The highest zstd level a DataSet or a procedure may choose; 22 when unset.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=22
	// +optional
	MaxLevel int32 `json:"maxLevel,omitempty"`
}

// CompressionAlgorithm is a compression algorithm a tier allows.
// +kubebuilder:validation:Enum="none";"zstd"
type CompressionAlgorithm string
