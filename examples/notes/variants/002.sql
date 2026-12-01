ALTER TABLE notes ADD COLUMN category TEXT NOT NULL DEFAULT 'general';
UPDATE notes SET body = body || ' migrated' WHERE id = 1;
