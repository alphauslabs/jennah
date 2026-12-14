package fleet

// LockDDL provisions the distributed-lock table in MainDB, applied by
// `jennah migrate`. hedge/spindle uses this single-row-per-lock table to elect
// and maintain the control-plane leader; `token` carries the commit timestamp
// hedge advances to renew the lease, so it needs allow_commit_timestamp.
// IF NOT EXISTS keeps re-running the migration safe.
var LockDDL = []string{
	`CREATE TABLE IF NOT EXISTS JennahLock (
		name STRING(MAX) NOT NULL,
		token TIMESTAMP OPTIONS (
			allow_commit_timestamp = true
		),
		owner STRING(MAX),
	) PRIMARY KEY (name)`,
}
