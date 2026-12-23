//go:build !linux

package service

func postgresFilesystemFree(string) (int64, error) {
	return 0, errPostgresDiskUnverified
}

func readLocalPostgresDataDirectory(int) (string, error) {
	return "", errPostgresDataDir
}
