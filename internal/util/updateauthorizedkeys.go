package util

import (
	"bufio"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/paularlott/knot/internal/log"
)

func UpdateAuthorizedKeys(keys []string, githubUsernames []string) error {
	var lines []string
	var combinedKeys string = ""

	log.Debug("Start updating authorized_keys")

	// Merge the keys into a single string
	for _, key := range keys {
		for _, sshKey := range SplitSSHPublicKeys(key) {
			combinedKeys += sshKey + "\n"
		}
	}

	// If the github username is not empty, then download the keys from github
	log.Debug("Downloading keys from GitHub")
	for _, githubUsername := range githubUsernames {
		githubKeys, err := GetGitHubKeys(githubUsername)
		if err != nil {
			// The rest still apply, so those no longer given are dropped
			log.WithError(err).Error("downloading keys from GitHub", "username", githubUsername)
			continue
		}
		combinedKeys += githubKeys + "\n"
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	// If the file doesn't exist, create it
	if _, err := os.Stat(filepath.Join(home, ".ssh", "authorized_keys")); os.IsNotExist(err) {
		// Create the .ssh folder if it doesn't exist and make it private
		err := os.MkdirAll(filepath.Join(home, ".ssh"), 0700)
		if err != nil {
			return err
		}
	} else {
		file, err := os.Open(filepath.Join(home, ".ssh", "authorized_keys"))
		if err != nil {
			return err
		}
		defer file.Close()

		scanner := bufio.NewScanner(file)
		inBlock := false
		for scanner.Scan() {
			line := scanner.Text()
			if strings.Contains(line, "#===KNOT-START===") {
				inBlock = true
			} else if strings.Contains(line, "#===KNOT-END===") {
				inBlock = false
			} else if !inBlock {
				lines = append(lines, line)
			}
		}

		if err := scanner.Err(); err != nil {
			return err
		}
	}

	// If keys then add them to the authorized_keys
	if combinedKeys != "" {
		log.Debug("Adding key to authorized_keys")

		lines = append(lines, "#===KNOT-START===")
		lines = append(lines, combinedKeys)
		lines = append(lines, "#===KNOT-END===")
	}

	// Write lines to authorized_keys file
	file, err := os.OpenFile(filepath.Join(home, ".ssh", "authorized_keys"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0700)
	if err != nil {
		return err
	}
	defer file.Close()

	for _, line := range lines {
		file.WriteString(line + "\n")
	}

	log.Debug("Done updating authorized_keys")

	return nil
}

// lastGitHubKeys holds the keys last downloaded, by username.
var lastGitHubKeys sync.Map

// GetGitHubKeys downloads the public keys from GitHub,
// https://github.com/<username>.keys, or returns those last downloaded if it
// can't.
func GetGitHubKeys(username string) (string, error) {
	keys, err := downloadGitHubKeys(username)
	if err != nil {
		if last, ok := lastGitHubKeys.Load(username); ok {
			log.WithError(err).Warn("can't download keys from GitHub, using those last downloaded", "username", username)
			return last.(string), nil
		}
		return "", err
	}
	lastGitHubKeys.Store(username, keys)
	return keys, nil
}

func downloadGitHubKeys(username string) (string, error) {
	log.Debug("Downloading keys from GitHub for", "username", username)

	// Download the keys from GitHub
	resp, err := http.Get("https://github.com/" + username + ".keys")
	if err != nil {
		return "", err
	}

	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	return string(body), nil
}

func GetGitHubKeysArray(username string) ([]string, error) {
	keys := []string{}

	ghKeys, err := GetGitHubKeys(username)
	if err != nil {
		return keys, err
	}

	scanner := bufio.NewScanner(strings.NewReader(ghKeys))
	for scanner.Scan() {
		keys = append(keys, scanner.Text())
	}

	if err := scanner.Err(); err != nil {
		return keys, err
	}

	return keys, nil
}
