package model

import "time"

const (
	// DeletedRecordMaxAge is how long a deleted record is remembered, in the
	// databases and in file storage, so that a server that was away learns of
	// the deletion rather than bringing the record back to the others.
	DeletedRecordMaxAge = 10 * 24 * time.Hour

	// MaxServerAbsence is how long a server may be out of its cluster and still
	// start in it. The days up to DeletedRecordMaxAge are for the servers to
	// tell each other of their deletions once it is back, its own last ones
	// included.
	MaxServerAbsence = 7 * 24 * time.Hour

	// HeartbeatCfgName is the CfgValue holding when this server last ran in a
	// cluster, in UTC. It is about this database, so backups leave it out.
	HeartbeatCfgName = "cluster_heartbeat"
)
