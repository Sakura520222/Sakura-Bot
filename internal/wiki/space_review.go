package wiki

// ValidateSpaceReview applies the source-review protocol to every generated paragraph.
func ValidateSpaceReview(decision *Review, count int) error {
	batch := make([]map[string]any, count)
	for i := range batch {
		batch[i] = map[string]any{"index": i + 1}
	}
	return validateReviewDecision(decision, batch)
}
