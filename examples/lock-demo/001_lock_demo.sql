ALTER TABLE items ADD COLUMN created_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE items ADD COLUMN stamped_at timestamptz NOT NULL DEFAULT clock_timestamp();
CREATE INDEX idx_items_name ON items (name);
ALTER TABLE items ADD CONSTRAINT fk_items_parent FOREIGN KEY (parent_id) REFERENCES parents(id);
