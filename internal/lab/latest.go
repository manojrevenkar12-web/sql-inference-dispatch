package lab

// CheckLatest checks the claims against the held-out results if they exist, otherwise against dev.
func CheckLatest(p Paths) ([]Claim, error) {
	var cs Claims
	if err := readJSON(p.f("configs", "claims.json"), &cs); err != nil {
		return nil, err
	}
	var out Output
	if err := readJSON(p.f("results", "heldout.json"), &out); err != nil {
		if err := readJSON(p.f("results", "dev.json"), &out); err != nil {
			return nil, err
		}
	}
	return Check(out.Summary, cs.Claims), nil
}
