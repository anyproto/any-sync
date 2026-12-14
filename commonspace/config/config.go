package config

type ConfigGetter interface {
	GetSpace() Config
}

type Config struct {
	GCTTL      int `yaml:"gcTTL"`
	SyncPeriod int `yaml:"syncPeriod"`
	// ReadOnlySyncPeriod is the least time, in seconds, between two comparisons of the
	// objects over one connection with a peer that would refuse the writes of this
	// account (see syncdeps.PushGate) and has nothing this side lacks. Zero means ten
	// sync periods.
	ReadOnlySyncPeriod   int  `yaml:"readOnlySyncPeriod"`
	KeepTreeDataInMemory bool `yaml:"keepTreeDataInMemory"`
}
