package version

const Version = "0.8.1"

// IndexVersion is incremented whenever the index schema or parser changes in a
// way that requires a full rebuild. Increment at most once per release and
// ensure daemon.ContractVersion also advances for that release so a new
// frontend replaces any daemon serving the previous release's index.
const IndexVersion = 18
