package domain

import "fmt"

// The programs Diskyard can read and write a restic-format backup
// repository with. A backup job names its own in its spec; a job that names
// none was made before there was a choice and uses restic. New jobs use
// Rustic where it can write the repository (jobs.ChooseBackupEngine).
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
