ALTER TABLE workspace_conversation
    ADD COLUMN runtime_mode ENUM('remote','inprocess') NOT NULL DEFAULT 'remote',
    ADD COLUMN last_event_seq BIGINT NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS harness_session_event (
    session_id VARCHAR(64) NOT NULL,
    seq BIGINT NOT NULL,
    event_key VARCHAR(160) COLLATE utf8mb4_bin NOT NULL,
    run_id VARCHAR(64) NOT NULL,
    event_type VARCHAR(40) NOT NULL,
    payload JSON NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    UNIQUE KEY uk_harness_event_seq (session_id, seq),
    UNIQUE KEY uk_harness_event_key (session_id, event_key),
    KEY idx_harness_event_run (session_id, run_id, seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS harness_compaction_checkpoint (
    session_id VARCHAR(64) NOT NULL,
    compact_upto_seq BIGINT NOT NULL,
    key_fact_snapshot JSON NOT NULL,
    summary MEDIUMTEXT NOT NULL,
    token_saved BIGINT NOT NULL,
    PRIMARY KEY (session_id, compact_upto_seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS harness_memory_item (
    user_id BIGINT NOT NULL,
    workspace_id BIGINT NOT NULL,
    memory_id VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
    status ENUM('ACTIVE','SUPERSEDED','INVALIDATED','DELETED') NOT NULL DEFAULT 'ACTIVE',
    version BIGINT NOT NULL DEFAULT 1,
    superseded_by VARCHAR(64) COLLATE utf8mb4_bin DEFAULT NULL,
    content MEDIUMTEXT NOT NULL,
    PRIMARY KEY (user_id, workspace_id, memory_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
