package mutagen

// SessionName returns the name of projectID's sync session for one
// repo or volume label, or for syncname.ConfigSyncLabel: devm-<projectID>-<label>.
// Names are for people reading `mutagen sync list`; devm finds a
// session by its labels (ProjectSelector, EntitySelector).
func SessionName(projectID, label string) string {
	return "devm-" + projectID + "-" + label
}
