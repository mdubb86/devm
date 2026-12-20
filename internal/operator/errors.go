package operator

// operatorBadRequest means a request asks for something the host would
// refuse as invalid, so the operator refuses it first and answers it as
// the host answers an invalid argument (400).
type operatorBadRequest struct{ Err error }

func (e *operatorBadRequest) Error() string { return e.Err.Error() }
func (e *operatorBadRequest) Unwrap() error { return e.Err }
