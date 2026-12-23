ALTER TABLE mcp_tokens ADD COLUMN allowed_target_ids TEXT NOT NULL DEFAULT '';
ALTER TABLE mcp_tokens ADD COLUMN allowed_folder_ids TEXT NOT NULL DEFAULT '';
ALTER TABLE mcp_tokens ADD COLUMN allowed_tags TEXT NOT NULL DEFAULT '';
ALTER TABLE mcp_tokens ADD COLUMN read_only_hint INTEGER NOT NULL DEFAULT 0;
