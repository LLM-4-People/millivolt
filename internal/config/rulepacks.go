package config

// RulePackMaxPathLen is the one byte cap for a rule-pack or plugin path
// setting. Validate enforces it on every plugin path field independently,
// and the rule-pack apply path reads the same owner, so the load gate and
// the apply gate cannot drift apart.
const RulePackMaxPathLen = 4096

// RulePackOrigin records which pack contributed which keys. ApplyRulePacks
// populates it on the merged snapshot; it is runtime metadata, not persisted
// policy: Config carries it yaml:"-" json:"-", so it never reaches the schema
// registry, the written config or the config revision. The Settings write
// path reads it from the live snapshot to keep pack-contributed keys out of
// the persisted file (a write-back would duplicate on the next pack merge).
type RulePackOrigin struct {
	File string   `json:"file"`
	Keys []string `json:"keys"`
}
