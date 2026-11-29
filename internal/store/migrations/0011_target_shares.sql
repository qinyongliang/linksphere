CREATE TABLE IF NOT EXISTS target_shares (
	id TEXT PRIMARY KEY,
	target_id TEXT NOT NULL REFERENCES ssh_targets(id) ON DELETE CASCADE,
	organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
	allow_ssh INTEGER NOT NULL DEFAULT 1,
	allow_web_terminal INTEGER NOT NULL DEFAULT 1,
	allow_file_transfer INTEGER NOT NULL DEFAULT 0,
	allow_port_forward INTEGER NOT NULL DEFAULT 0,
	allow_desktop INTEGER NOT NULL DEFAULT 0,
	created_by TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	UNIQUE (target_id, organization_id)
);

CREATE INDEX IF NOT EXISTS idx_target_shares_target ON target_shares (target_id);
CREATE INDEX IF NOT EXISTS idx_target_shares_organization ON target_shares (organization_id);
