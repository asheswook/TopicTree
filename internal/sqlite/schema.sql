-- Knowledge tree schema on SQLite: internal/postgres/schema.sql (upstream
-- migration 064 plus this product's workspaces and messages) translated.
--   uuid         -> TEXT (lowercase, as Postgres prints uuids)
--   jsonb        -> TEXT, CHECK json_valid and the JSON type
--   uuid[]       -> TEXT JSON array of uuids
--   timestamptz  -> INTEGER microseconds since the Unix epoch (UTC)
--   vector(1024) -> BLOB of 1024 little-endian IEEE 754 float32 (4096 bytes)
--   numeric      -> REAL (the stores only write float64 values)
--   bigserial    -> INTEGER PRIMARY KEY AUTOINCREMENT (ids are never reused)
--   plpgsql trigger functions -> triggers with RAISE(ABORT, ...)
-- There is no HNSW index: dense search is exact, computed in Go.
-- Idempotent: Open runs it on every start.

CREATE TABLE IF NOT EXISTS workspaces (
 id TEXT PRIMARY KEY, created_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000000 AS INTEGER))
) STRICT;

CREATE TABLE IF NOT EXISTS messages (
 workspace_id TEXT NOT NULL REFERENCES workspaces(id), id TEXT NOT NULL,
 conversation_id TEXT NOT NULL, task_id TEXT,
 role TEXT NOT NULL CHECK(role IN ('user','assistant')),
 sequence INTEGER NOT NULL, content TEXT NOT NULL,
 synthetic INTEGER NOT NULL DEFAULT 0 CHECK(synthetic IN (0,1)),
 retention_allowed INTEGER NOT NULL DEFAULT 0 CHECK(retention_allowed IN (0,1)),
 response_to_message_id TEXT,
 applied_user_ids TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(applied_user_ids) AND json_type(applied_user_ids)='array'),
 created_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000000 AS INTEGER)),
 PRIMARY KEY(workspace_id,id),
 UNIQUE(workspace_id,conversation_id,id)
) STRICT;
CREATE INDEX IF NOT EXISTS messages_conversation ON messages(workspace_id,conversation_id,sequence);
-- PutExchange assigns max(sequence)+1 per workspace.
CREATE INDEX IF NOT EXISTS messages_sequence ON messages(workspace_id,sequence);

-- The growth memo per workspace (upstream: the daemon's SQLite).
CREATE TABLE IF NOT EXISTS knowledge_tree_memo (
 workspace_id TEXT PRIMARY KEY REFERENCES workspaces(id),
 memo TEXT NOT NULL CHECK(json_valid(memo) AND json_type(memo)='object'),
 updated_at INTEGER NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS knowledge_nodes (
 workspace_id TEXT NOT NULL REFERENCES workspaces(id), id TEXT NOT NULL,
 parent_id TEXT, kind TEXT NOT NULL CHECK(kind IN ('topic','rule','event')),
 title TEXT NOT NULL CHECK(length(trim(title, ' '))>0),
 aliases TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(aliases) AND json_type(aliases)='array'),
 summary TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(summary) AND json_type(summary)='array' AND json_array_length(summary)<=24),
 entities TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(entities) AND json_type(entities)='array'),
 status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','archived','merged')),
 merged_into TEXT, depth INTEGER NOT NULL DEFAULT 0 CHECK(depth>=0), revision INTEGER NOT NULL DEFAULT 0 CHECK(revision>=0),
 embedding BLOB CHECK(embedding IS NULL OR length(embedding)=4096),
 embedded_sha256 TEXT CHECK(embedded_sha256 IS NULL OR (length(embedded_sha256)=64 AND embedded_sha256 NOT GLOB '*[^a-f0-9]*')),
 created_sequence INTEGER NOT NULL, updated_sequence INTEGER NOT NULL,
 created_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000000 AS INTEGER)),
 updated_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000000 AS INTEGER)),
 PRIMARY KEY(workspace_id,id),
 FOREIGN KEY(workspace_id,parent_id) REFERENCES knowledge_nodes(workspace_id,id) DEFERRABLE INITIALLY DEFERRED,
 FOREIGN KEY(workspace_id,merged_into) REFERENCES knowledge_nodes(workspace_id,id) DEFERRABLE INITIALLY DEFERRED,
 CHECK(parent_id IS NOT id), CHECK(merged_into IS NOT id),
 CHECK((status='merged')=(merged_into IS NOT NULL)),
 CHECK((embedding IS NULL)=(embedded_sha256 IS NULL))
) STRICT;
CREATE INDEX IF NOT EXISTS knowledge_node_parent ON knowledge_nodes(workspace_id,parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS knowledge_node_live ON knowledge_nodes(workspace_id,status);

CREATE TABLE IF NOT EXISTS knowledge_node_members (
 workspace_id TEXT NOT NULL, node_id TEXT NOT NULL, user_message_id TEXT NOT NULL,
 role TEXT NOT NULL CHECK(role IN ('owner','mention')),
 created_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000000 AS INTEGER)),
 PRIMARY KEY(workspace_id,node_id,user_message_id),
 FOREIGN KEY(workspace_id,node_id) REFERENCES knowledge_nodes(workspace_id,id) DEFERRABLE INITIALLY DEFERRED,
 FOREIGN KEY(workspace_id,user_message_id) REFERENCES messages(workspace_id,id)
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS knowledge_member_owner ON knowledge_node_members(workspace_id,user_message_id) WHERE role='owner';
CREATE INDEX IF NOT EXISTS knowledge_member_message ON knowledge_node_members(workspace_id,user_message_id);
CREATE TRIGGER IF NOT EXISTS knowledge_member_source BEFORE INSERT ON knowledge_node_members FOR EACH ROW
 WHEN NOT EXISTS(SELECT 1 FROM messages m WHERE m.workspace_id=NEW.workspace_id AND m.id=NEW.user_message_id AND m.role='user' AND NOT m.synthetic)
 BEGIN SELECT RAISE(ABORT, 'Knowledge membership requires a real user message'); END;
CREATE TRIGGER IF NOT EXISTS knowledge_member_source_update BEFORE UPDATE OF user_message_id ON knowledge_node_members FOR EACH ROW
 WHEN NOT EXISTS(SELECT 1 FROM messages m WHERE m.workspace_id=NEW.workspace_id AND m.id=NEW.user_message_id AND m.role='user' AND NOT m.synthetic)
 BEGIN SELECT RAISE(ABORT, 'Knowledge membership requires a real user message'); END;

CREATE TABLE IF NOT EXISTS knowledge_noise (
 workspace_id TEXT NOT NULL, user_message_id TEXT NOT NULL,
 created_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000000 AS INTEGER)),
 PRIMARY KEY(workspace_id,user_message_id),
 FOREIGN KEY(workspace_id,user_message_id) REFERENCES messages(workspace_id,id)
) STRICT;

CREATE TABLE IF NOT EXISTS knowledge_links (
 workspace_id TEXT NOT NULL, from_node TEXT NOT NULL, to_node TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('branch','part_of','reference','governs')),
 evidence TEXT NOT NULL CHECK(json_valid(evidence) AND json_type(evidence)='array' AND json_array_length(evidence)>0),
 confidence REAL NOT NULL CHECK(confidence BETWEEN 0 AND 1), revision INTEGER NOT NULL DEFAULT 1 CHECK(revision>0),
 created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
 PRIMARY KEY(workspace_id,from_node,to_node,kind),
 FOREIGN KEY(workspace_id,from_node) REFERENCES knowledge_nodes(workspace_id,id) DEFERRABLE INITIALLY DEFERRED,
 FOREIGN KEY(workspace_id,to_node) REFERENCES knowledge_nodes(workspace_id,id) DEFERRABLE INITIALLY DEFERRED,
 CHECK(from_node<>to_node)
) STRICT;
CREATE INDEX IF NOT EXISTS knowledge_link_reverse ON knowledge_links(workspace_id,to_node);

CREATE TABLE IF NOT EXISTS knowledge_entities (
 workspace_id TEXT NOT NULL, user_message_id TEXT NOT NULL,
 entities TEXT NOT NULL CHECK(json_valid(entities) AND json_type(entities)='array'),
 PRIMARY KEY(workspace_id,user_message_id),
 FOREIGN KEY(workspace_id,user_message_id) REFERENCES messages(workspace_id,id)
) STRICT;

CREATE TABLE IF NOT EXISTS knowledge_ops (
 id INTEGER PRIMARY KEY AUTOINCREMENT, workspace_id TEXT NOT NULL REFERENCES workspaces(id), user_message_id TEXT,
 op TEXT NOT NULL,
 before TEXT NOT NULL CHECK(json_valid(before)), after TEXT NOT NULL CHECK(json_valid(after)),
 created_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000000 AS INTEGER)),
 FOREIGN KEY(workspace_id,user_message_id) REFERENCES messages(workspace_id,id)
) STRICT;
CREATE INDEX IF NOT EXISTS knowledge_ops_workspace ON knowledge_ops(workspace_id,id);
CREATE TRIGGER IF NOT EXISTS knowledge_op_immutable_update BEFORE UPDATE ON knowledge_ops
 BEGIN SELECT RAISE(ABORT, 'Knowledge operations are append-only'); END;
CREATE TRIGGER IF NOT EXISTS knowledge_op_immutable_delete BEFORE DELETE ON knowledge_ops
 BEGIN SELECT RAISE(ABORT, 'Knowledge operations are append-only'); END;

CREATE TABLE IF NOT EXISTS knowledge_tree_queue (
 id INTEGER PRIMARY KEY AUTOINCREMENT, workspace_id TEXT NOT NULL REFERENCES workspaces(id), user_message_id TEXT NOT NULL,
 conversation_id TEXT NOT NULL, sequence INTEGER NOT NULL,
 state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','claimed','done','parked')),
 attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts>=0), retry_at INTEGER NOT NULL,
 claimed_until INTEGER, claim_id TEXT, last_error TEXT,
 created_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000000 AS INTEGER)),
 updated_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000000 AS INTEGER)),
 UNIQUE(workspace_id,user_message_id),
 FOREIGN KEY(workspace_id,conversation_id,user_message_id) REFERENCES messages(workspace_id,conversation_id,id),
 CHECK((state='claimed')=(claimed_until IS NOT NULL))
) STRICT;
CREATE INDEX IF NOT EXISTS knowledge_queue_open ON knowledge_tree_queue(workspace_id,sequence) WHERE state IN ('pending','claimed');
CREATE INDEX IF NOT EXISTS knowledge_queue_parked ON knowledge_tree_queue(workspace_id) WHERE state='parked';

-- Agent turns (docs/ADAPTERS.md): the prompt an adapter recorded, waiting
-- for its reply. Rows older than tree.TurnTTL are dropped.
CREATE TABLE IF NOT EXISTS agent_turns (
 workspace_id TEXT NOT NULL REFERENCES workspaces(id),
 agent TEXT NOT NULL, session_id TEXT NOT NULL, turn_key TEXT NOT NULL,
 conversation_id TEXT NOT NULL, user_message_id TEXT NOT NULL, assistant_message_id TEXT NOT NULL,
 prompt TEXT NOT NULL, reply TEXT,
 created_at INTEGER NOT NULL, completed_at INTEGER,
 PRIMARY KEY(workspace_id,agent,session_id,turn_key)
) STRICT;
CREATE INDEX IF NOT EXISTS agent_turns_created ON agent_turns(workspace_id,created_at);
