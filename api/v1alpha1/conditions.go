package v1alpha1

import corev1 "k8s.io/api/core/v1"

// ConditionType represents the type of condition.
type ConditionType = string

// ConditionReason represents the reason for a condition's Status.
type ConditionReason = string

// Common condition types and reasons for all resources.
const (
	// ConditionTypeSpecValid indicates that the Custom Resource passes validation.
	ConditionTypeSpecValid     ConditionType   = "SpecValid"
	ConditionReasonSpecInvalid ConditionReason = "SpecInvalid"
	ConditionReasonSpecValid   ConditionReason = "SpecValid"

	// ConditionTypeReconcileSucceeded indicates that latest reconciliation was successful.
	ConditionTypeReconcileSucceeded     ConditionType   = "ReconcileSucceeded"
	ConditionReasonStepFailed           ConditionReason = "ReconcileStepFailed"
	ConditionReasonReconcileFinished    ConditionReason = "ReconcileFinished"
	ConditionReasonReconciliationPaused ConditionReason = "ReconciliationPaused"

	// ConditionTypeReplicaStartupSucceeded indicates that all replicas of the cluster are able to start.
	ConditionTypeReplicaStartupSucceeded ConditionType   = "ReplicaStartupSucceeded"
	ConditionReasonReplicasRunning       ConditionReason = "ReplicasRunning"
	ConditionReasonReplicaError          ConditionReason = "ReplicaError"

	// ConditionTypeHealthy indicates that all replicas of the cluster are ready to accept connections.
	ConditionTypeHealthy            ConditionType   = "Healthy"
	ConditionReasonReplicasReady    ConditionReason = "ReplicasReady"
	ConditionReasonReplicasNotReady ConditionReason = "ReplicasNotReady"

	// ConditionTypeClusterSizeAligned indicates that cluster replica amount matches the requested value.
	ConditionTypeClusterSizeAligned ConditionType   = "ClusterSizeAligned"
	ConditionReasonUpToDate         ConditionReason = "UpToDate"
	ConditionReasonScalingDown      ConditionReason = "ScalingDown"
	ConditionReasonScalingUp        ConditionReason = "ScalingUp"

	// ConditionTypeConfigurationInSync indicates that cluster configuration is in desired state.
	ConditionTypeConfigurationInSync    ConditionType   = "ConfigurationInSync"
	ConditionReasonConfigurationChanged ConditionReason = "ConfigurationChanged"
	ConditionReasonConfigReloadFailed   ConditionReason = "ConfigReloadFailed"
	ConditionReasonConfigReloadPending  ConditionReason = "ConfigReloadPending"

	// ConditionTypeVersionInSync indicates that all replicas report the same version.
	ConditionTypeVersionInSync        ConditionType   = "VersionInSync"
	ConditionReasonVersionMatch       ConditionReason = "VersionMatch"
	ConditionReasonVersionMismatch    ConditionReason = "VersionMismatch"
	ConditionReasonVersionPending     ConditionReason = "VersionPending"
	ConditionReasonVersionProbeFailed ConditionReason = "VersionProbeFailed"

	// ConditionTypeVersionUpgraded indicates whether latest version within upgrade channel selected.
	ConditionTypeVersionUpgraded        ConditionType   = "VersionUpgraded"
	ConditionReasonWrongReleaseChannel  ConditionReason = "WrongReleaseChannel"
	ConditionReasonMinorUpdateAvailable ConditionReason = "MinorUpdateAvailable"
	ConditionReasonMajorUpdateAvailable ConditionReason = "MajorUpdateAvailable"
	ConditionReasonVersionOutdated      ConditionReason = "VersionOutdated"
	ConditionReasonUpgradeCheckFailed   ConditionReason = "UpgradeCheckFailed"

	// ConditionTypeReady indicates that cluster is ready to serve client requests.
	ConditionTypeReady                      ConditionType   = "Ready"
	ClickHouseConditionAllShardsReady       ConditionReason = "AllShardsReady"
	ClickHouseConditionSomeShardsNotReady   ConditionReason = "SomeShardsNotReady"
	KeeperConditionReasonStandaloneReady    ConditionReason = "StandaloneReady"
	KeeperConditionReasonClusterReady       ConditionReason = "ClusterReady"
	KeeperConditionReasonNoLeader           ConditionReason = "NoLeader"
	KeeperConditionReasonInconsistentState  ConditionReason = "InconsistentState"
	KeeperConditionReasonNotEnoughFollowers ConditionReason = "NotEnoughFollowers"
)

// ClickHouseCluster specific condition types and reasons.
const (
	// ClickHouseConditionTypeSchemaInSync indicates that databases were created on all new replicas and deleted
	// replicas metadata was removed. This condition indicates that newly created replicas are ready to use or cluster
	// should operate normally after scale down, but it does not mean that all replicas have the same schema.
	ClickHouseConditionTypeSchemaInSync ConditionType = "SchemaInSync"

	ClickHouseConditionSchemaSyncDisabled           ConditionReason = "SchemaSyncDisabled"
	ClickHouseConditionReplicasInSync               ConditionReason = "ReplicasInSync"
	ClickHouseConditionDatabasesNotCreated          ConditionReason = "DatabasesNotCreated"
	ClickHouseConditionDefaultDatabaseNotReplicated ConditionReason = "DefaultDatabaseNotReplicated"
	ClickHouseConditionReplicasNotCleanedUp         ConditionReason = "ReplicasNotCleanedUp"

	// ClickHouseConditionTypeExternalSecretValid indicates whether the externally managed Secret contains all required keys.
	// This condition is present only when spec.externalSecret is configured; it is removed when externalSecret is unset.
	ClickHouseConditionTypeExternalSecretValid      ConditionType   = "ExternalSecretValid"
	ClickHouseConditionReasonExternalSecretValid    ConditionReason = "ExternalSecretValid"
	ClickHouseConditionReasonExternalSecretNotFound ConditionReason = "ExternalSecretNotFound"
	ClickHouseConditionReasonExternalSecretInvalid  ConditionReason = "ExternalSecretInvalid"

	// ClickHouseConditionReasonPingImpossible is a special condition reason. It is set in case the operator cannot
	// create a client to ping replica, but it may be healthy.
	ClickHouseConditionReasonPingImpossible ConditionReason = "PingImpossible"
)

// KeeperCluster specific condition types and reasons.
const (
	// KeeperConditionTypeScaleAllowed indicates that cluster is ready to change quorum size.
	KeeperConditionTypeScaleAllowed ConditionType = "ScaleAllowed"

	KeeperConditionReasonReplicaHasPendingChanges ConditionReason = "ReplicaHasPendingChanges"
	KeeperConditionReasonReplicaNotReady          ConditionReason = "ReplicaNotReady"
	KeeperConditionReasonNoQuorum                 ConditionReason = "NoQuorum"
	KeeperConditionReasonWaitingFollowers         ConditionReason = "WaitingFollowers"
	KeeperConditionReasonReadyToScale             ConditionReason = "ReadyToScale"
)

// ClickHouseBackup and ClickHouseRestore specific condition types and reasons.
const (
	// BackupConditionTypeCompleted indicates that the backup or the restore finished successfully.
	BackupConditionTypeCompleted ConditionType = "Completed"

	BackupConditionReasonSucceeded          ConditionReason = "Succeeded"
	BackupConditionReasonInProgress         ConditionReason = "InProgress"
	BackupConditionReasonFailed             ConditionReason = "Failed"
	BackupConditionReasonStateLost          ConditionReason = "StateLost"
	BackupConditionReasonClusterNotFound    ConditionReason = "ClusterNotFound"
	BackupConditionReasonClusterNotReady    ConditionReason = "ClusterNotReady"
	BackupConditionReasonCredentialsInvalid ConditionReason = "CredentialsInvalid"
	BackupConditionReasonBackupNotFound     ConditionReason = "BackupNotFound"
	BackupConditionReasonBackupNotCompleted ConditionReason = "BackupNotCompleted"
	BackupConditionReasonBackupFailed       ConditionReason = "BackupFailed"
)

// ClickHouseScheduledBackup specific condition types and reasons.
const (
	// ScheduledBackupConditionTypeScheduled indicates that the schedule is valid and creates backups.
	ScheduledBackupConditionTypeScheduled ConditionType = "Scheduled"

	ScheduledBackupConditionReasonActive          ConditionReason = "Active"
	ScheduledBackupConditionReasonSuspended       ConditionReason = "Suspended"
	ScheduledBackupConditionReasonInvalidSchedule ConditionReason = "InvalidSchedule"
)

// Special condition added to the ClickHouseCluster pods to indicate that replica is initialized by the operator.
const (
	ReplicaInitializedCondition corev1.PodConditionType = "clickhouse.com/ReplicaInitialized"
	ReplicaInitializedReason    ConditionReason         = "ReplicaInitialized"
	ReplicaNotInitializedReason ConditionReason         = "ReplicaNotInitialized"
	ReplicaDeletionReason       ConditionReason         = "ReplicaScheduledForDeletion"
)
