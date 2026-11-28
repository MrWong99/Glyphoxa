package bundle

// SetImportStoreForTest points the handler's import at st instead of its
// Postgres store, so the upload mounts' whole path — the 200 body included —
// can be driven without a database. It lives in a _test file so the seam never
// reaches the production API.
func (h *Handler) SetImportStoreForTest(st TxRunner) { h.importStore = st }
