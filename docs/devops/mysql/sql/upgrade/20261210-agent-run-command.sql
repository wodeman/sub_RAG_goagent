CREATE TABLE IF NOT EXISTS agent_run_command (
    id BIGINT NOT NULL AUTO_INCREMENT,
    command_id VARCHAR(64) NOT NULL,
    run_id VARCHAR(64) NOT NULL,
    command_type VARCHAR(32) NOT NULL,
    issued_at VARCHAR(40) NOT NULL,
    payload JSON NOT NULL,
    decision VARCHAR(16) NOT NULL DEFAULT 'UNKNOWN',
    send_lease_until DATETIME(6) DEFAULT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uk_agent_run_command_id (command_id),
    KEY idx_agent_run_command_run_decision (run_id, decision, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
