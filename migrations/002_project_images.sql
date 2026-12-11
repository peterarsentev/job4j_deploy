CREATE TABLE project_images (
    image TEXT PRIMARY KEY,
    project_id BIGINT NOT NULL REFERENCES projects(id)
);
