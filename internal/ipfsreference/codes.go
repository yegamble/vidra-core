package ipfsreference

// PermanentRefusalCodes are the enroller's refusal codes that cannot heal until
// the video changes, so it retries them only on its long permanent-refusal
// delay. Here so the admin status page, which may not import the enroller, can
// count them; codes_test.go holds this to enroll.go's permanentCodes.
func PermanentRefusalCodes() []string {
	return []string{"shared_master", "invalid_tree", "too_many_objects", "too_large",
		"over_daily_budget", "dangling_reference", "unreferenced", "bad_playlist"}
}
