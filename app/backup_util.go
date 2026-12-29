package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// BackupConfig holds configuration for creating backups
type BackupConfig struct {
	// SourcePath is the full path to the file to backup
	SourcePath string
	// BackupDir is the directory where backups should be stored
	// If empty, uses a 'backup' subdirectory relative to the source file
	BackupDir string
	// Permissions are the most the backup may have. It never has more than the
	// source file, whose permissions it gets when this is 0.
	Permissions os.FileMode
	// PreserveDirectory whether to preserve the original directory structure in backup folder
	PreserveDirectory bool
}

// BackupResult contains information about the created backup
type BackupResult struct {
	BackupPath string
	Timestamp  string
	Success    bool
	Error      error
}

// CreateBackup creates a timestamped backup of a file in a centralized backup directory
func CreateBackup(config BackupConfig) (*BackupResult, error) {
	result := &BackupResult{
		Timestamp: time.Now().Format("20060102_150405"),
	}

	// Read source file
	sourceData, permissions, err := readWithPermissions(config.SourcePath)
	if err != nil {
		result.Error = fmt.Errorf("failed to read source file: %w", err)
		return result, result.Error
	}
	if config.Permissions != 0 {
		permissions &= config.Permissions
	}

	// Determine backup directory
	backupDir := config.BackupDir
	if backupDir == "" {
		// Use backup folder in the same directory as source file
		sourceDir := filepath.Dir(config.SourcePath)
		backupDir = filepath.Join(sourceDir, "backup")
	}

	// Create backup directory if it doesn't exist
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		result.Error = fmt.Errorf("failed to create backup directory: %w", err)
		return result, result.Error
	}

	// Construct backup filename
	var backupPath string
	if config.PreserveDirectory {
		// Preserve directory structure
		sourceAbs, err := filepath.Abs(config.SourcePath)
		if err != nil {
			result.Error = fmt.Errorf("failed to get absolute path: %w", err)
			return result, result.Error
		}
		relPath, err := filepath.Rel(filepath.Dir(backupDir), sourceAbs)
		if err != nil {
			result.Error = fmt.Errorf("failed to get relative path: %w", err)
			return result, result.Error
		}
		backupPath = filepath.Join(backupDir, relPath)
	} else {
		// Just use filename
		sourceName := filepath.Base(config.SourcePath)
		backupPath = filepath.Join(backupDir, sourceName)
	}

	// Add timestamp to filename
	backupPath = fmt.Sprintf("%s.backup_%s", backupPath, result.Timestamp)

	// Create backup directory structure if needed
	backupFileDir := filepath.Dir(backupPath)
	if err := os.MkdirAll(backupFileDir, 0755); err != nil {
		result.Error = fmt.Errorf("failed to create backup file directory: %w", err)
		return result, result.Error
	}

	// Write backup file
	err = writeNewFile(backupPath, sourceData, permissions)
	if errors.Is(err, os.ErrExist) {
		// Handle collision by adding microseconds
		microTimestamp := time.Now().Format("20060102_150405.000000")
		backupPath = fmt.Sprintf("%s.backup_%s", filepath.Join(backupDir, filepath.Base(config.SourcePath)), microTimestamp)
		err = writeNewFile(backupPath, sourceData, permissions)
	}
	if err != nil {
		result.Error = fmt.Errorf("failed to write backup file: %w", err)
		return result, result.Error
	}

	result.BackupPath = backupPath
	result.Success = true
	return result, nil
}

// readWithPermissions returns the content of a file and its permissions.
func readWithPermissions(path string) ([]byte, os.FileMode, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	data, err := io.ReadAll(f)
	return data, info.Mode().Perm(), err
}

// writeNewFile creates a file with permissions, so its content is at no moment
// open to more users. An existing file is os.ErrExist and stays as it is.
func writeNewFile(path string, data []byte, permissions os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, permissions)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// CreateProjectBackup creates a backup for project YAML files in project/backup/
func CreateProjectBackup(yamlPath string) (string, error) {
	config := BackupConfig{
		SourcePath: yamlPath,
		BackupDir:  filepath.Join(filepath.Dir(yamlPath), "backup"),
	}

	result, err := CreateBackup(config)
	if err != nil {
		return "", err
	}

	return result.BackupPath, nil
}

// CreateAWSConfigBackup creates a backup for AWS config files (~/.aws/config) with restricted permissions
func CreateAWSConfigBackup(configPath string) (string, error) {
	config := BackupConfig{
		SourcePath:  configPath,
		BackupDir:   filepath.Join(filepath.Dir(configPath), "backup"),
		Permissions: 0600, // More restrictive for AWS credentials
	}

	result, err := CreateBackup(config)
	if err != nil {
		return "", err
	}

	return result.BackupPath, nil
}

// CreateFileBackupWithPermissions creates a backup with at most the given
// permissions
func CreateFileBackupWithPermissions(filePath string, permissions os.FileMode) (string, error) {
	config := BackupConfig{
		SourcePath:  filePath,
		BackupDir:   filepath.Join(filepath.Dir(filePath), "backup"),
		Permissions: permissions,
	}

	result, err := CreateBackup(config)
	if err != nil {
		return "", err
	}

	return result.BackupPath, nil
}
