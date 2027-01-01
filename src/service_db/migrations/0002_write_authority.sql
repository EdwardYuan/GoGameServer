CREATE TABLE IF NOT EXISTS partition_write_authority (
    partition_id VARBINARY(128) NOT NULL PRIMARY KEY,
    generation BIGINT UNSIGNED NOT NULL,
    game_instance VARBINARY(128) NOT NULL,
    process_id BINARY(16) NOT NULL,
    operation_id VARBINARY(128) NOT NULL,
    CHECK (OCTET_LENGTH(partition_id) > 0),
    CHECK (generation > 0),
    CHECK (OCTET_LENGTH(game_instance) > 0),
    CHECK (OCTET_LENGTH(operation_id) > 0)
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS player_partition_bindings (
    player_id VARBINARY(128) NOT NULL PRIMARY KEY,
    partition_id VARBINARY(128) NOT NULL,
    FOREIGN KEY (partition_id) REFERENCES partition_write_authority (partition_id),
    CHECK (OCTET_LENGTH(player_id) > 0)
) ENGINE=InnoDB;
