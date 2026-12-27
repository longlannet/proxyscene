package manager

func (a *App) writeXrayConfigTo(st *Store, path string) error {
	data, err := a.renderXrayConfig(st)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

func (a *App) testNode(n Node) error {
	ctx, cancel := nodeProbeSignalContext()
	defer cancel()
	_, err := a.probeNode(ctx, n)
	return err
}
