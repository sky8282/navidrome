-- +goose Up
ALTER TABLE media_file ADD COLUMN media_type varchar(16) NOT NULL DEFAULT 'audio';
CREATE INDEX IF NOT EXISTS media_file_media_type ON media_file(media_type);

-- +goose Down
DROP INDEX IF EXISTS media_file_media_type;
ALTER TABLE media_file DROP COLUMN media_type;