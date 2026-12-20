package host

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/repohelpers"
)

// The classifiers decide at the source which errors are the user's to
// fix; everything else stays a daemon failure.
func TestOpErrorClassifiers(t *testing.T) {
	var conflict *ConflictError
	var precondition *PreconditionError

	assert.ErrorAs(t, folderBindingError(&FolderBoundError{Folder: "/x", Bound: "a", Requested: "b"}), &conflict)
	assert.EqualError(t, folderBindingError(errors.New("disk")), "folder record: disk")
	assert.NoError(t, folderBindingError(nil))

	assert.ErrorAs(t, approvedConfigError(errNotApproved), &conflict)
	assert.ErrorAs(t, approvedConfigError(fmt.Errorf("x: %w", config.ErrRefusedConfigFile)), &conflict)
	assert.ErrorAs(t, approvedConfigError(fmt.Errorf("%w: bad yaml", errApprovedConfigInvalid)), &conflict)
	assert.EqualError(t, approvedConfigError(errors.New("disk")), "approved config: disk")

	assert.ErrorAs(t, egressPolicyError(fmt.Errorf("resolve secrets: %w", &MissingSecretsError{Names: []string{"k"}})), &precondition)
	assert.ErrorAs(t, egressPolicyError(&repohelpers.NoOriginError{}), &precondition)
	assert.EqualError(t, egressPolicyError(errors.New("resolve repo hosts: boom")), "resolve repo hosts: boom")
	assert.False(t, errors.As(egressPolicyError(errors.New("boom")), &precondition))
}
