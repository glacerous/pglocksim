CREATE TABLE items (
  id bigserial PRIMARY KEY,
  parent_id bigint NOT NULL,
  name text NOT NULL
);

CREATE TABLE parents (
  id bigserial PRIMARY KEY,
  label text NOT NULL
);
