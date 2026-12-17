package domain

import "fmt"

// The programs Diskyard can read a restic-format backup repository with.
// restic makes and reads Diskyard's backups and is the default. Rustic
// reads the same repositories; Diskyard uses it only to list snapshots and
// files, check a repository and restore from it, never to write.
const (
	BackupEngineRestic = "restic"
	BackupEngineRustic = "rustic"
)

// ValidateBackupEngine accepts "" (restic), "restic" and "rustic".
func ValidateBackupEngine(engine string) error {
	switch engine {
	case "", BackupEngineRestic, BackupEngineRustic:
		return nil
	}
	return fmt.Errorf("unknown backup engine %q (want restic or rustic)", engine)
}

// BackupEngineName is the program engine names: restic when it is empty.
func BackupEngineName(engine string) string {
	if engine == "" {
		return BackupEngineRestic
	}
	return engine
}
