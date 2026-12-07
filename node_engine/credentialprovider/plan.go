package credentialprovider

// PullPlan says how a runtime obtains a job's image.
type PullPlan int

const (
	// UseLocalImage runs the image already in the local store without
	// asking the registry.
	UseLocalImage PullPlan = iota
	// PullAnonymously asks the registry without a credential.
	PullAnonymously
	// PullWithCredential asks the registry with the credential from the
	// job's provider, and the image is recorded as pulled with one.
	PullWithCredential
)

func (p PullPlan) String() string {
	switch p {
	case UseLocalImage:
		return "use local image"
	case PullAnonymously:
		return "pull anonymously"
	case PullWithCredential:
		return "pull with credential"
	default:
		return "unknown"
	}
}

// PlanPull decides how to obtain an image so that the local image store
// never hands a private image to a job the registry would refuse it to
// (the idea of Kubernetes KEP-2535).
//
//   - A job with an image_pull_secret always pulls with its credential, even
//     when the image is present. The provider's answer alone is not enough:
//     it says the job may use its credential, not that the credential grants
//     this repository, so the registry has to accept it. Layers already in
//     the store are not downloaded again, so this costs a manifest request.
//   - A job without one uses a present image only if that image was not
//     pulled with a credential. Otherwise it pulls anonymously: if the
//     registry serves the image to anyone, the pull replaces the record and
//     its mark, and the image is public; if not, the deployment fails.
//   - An image present from before this record existed carries no mark and
//     is used as before.
func PlanPull(hasPullSecret, imagePresent, pulledWithCredential bool) PullPlan {
	switch {
	case hasPullSecret:
		return PullWithCredential
	case !imagePresent || pulledWithCredential:
		return PullAnonymously
	default:
		return UseLocalImage
	}
}
