package config

type ConfigGetter interface {
	GetSpace() Config
}

type Config struct {
	GCTTL      int `yaml:"gcTTL"`
	SyncPeriod int `yaml:"syncPeriod"`
	// ReadOnlySyncPeriod is the least time, in seconds, between two comparisons of the
	// objects with a peer that would refuse the writes of this account (see
	// syncdeps.PushGate), has nothing this side lacks and has not changed, while this
	// side changes. With neither side changed they are compared once an hour. Zero
	// means ten sync periods.
	ReadOnlySyncPeriod   int  `yaml:"readOnlySyncPeriod"`
	KeepTreeDataInMemory bool `yaml:"keepTreeDataInMemory"`
	// HandlersCloseTimeout is the time, in seconds, a closing space waits for the sync
	// handler calls it cancelled. Zero cancels them without waiting.
	HandlersCloseTimeout int `yaml:"handlersCloseTimeout"`
}
