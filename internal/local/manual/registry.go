//go:build !mediakit_cloud_only

package manual

import "mediakit-cli/internal/local/core"

func register(entries []core.Registration, command string, deps []string, fn localHandler) []core.Registration {
	return append(entries, core.Registration{
		Command:      command,
		Source:       "manual",
		Dependencies: deps,
		Handler:      core.HandlerFunc(fn),
	})
}

// Registrations returns all hand-maintained local handlers.
func Registrations() []core.Registration {
	ff := []string{"ffmpeg"}
	ffp := []string{"ffmpeg", "ffprobe"}
	var entries []core.Registration

	// Image capabilities implemented with FFmpeg filters.
	entries = register(entries, "adjust-image-color", ff, handleAdjustImageColor)
	entries = register(entries, "flip-image", ff, handleFlipImage)
	entries = register(entries, "invert-image", ff, handleInvertImage)
	entries = register(entries, "gaussian-blur-image", ff, handleGaussianBlurImage)
	entries = register(entries, "sharpen-image", ff, handleSharpenImage)
	entries = register(entries, "compress-image", ff, handleCompressImage)
	entries = register(entries, "slim-image", ff, handleSlimImage)
	entries = register(entries, "enhance-image", ffp, handleEnhanceImage)
	entries = register(entries, "crop-image", ffp, handleCropImage)
	entries = register(entries, "resize-image", ffp, handleResizeImage)
	entries = register(entries, "rotate-image", ffp, handleRotateImage)
	entries = register(entries, "round-corner-image", ffp, handleRoundCornerImage)
	entries = register(entries, "mosaic-image", ffp, handleMosaicImage)
	entries = register(entries, "add-image-watermark", ffp, handleAddImageWatermark)
	entries = register(entries, "probe-image-metadata", ffp, handleProbeImageMetadata)

	// Video capabilities implemented with FFmpeg / FFprobe.
	entries = register(entries, "crop-video", ffp, handleCropVideo)
	entries = register(entries, "rotate-video", ffp, handleRotateVideo)
	entries = register(entries, "apply-video-filter", ffp, handleApplyVideoFilter)
	entries = register(entries, "apply-camera-motion", ffp, handleApplyCameraMotion)
	entries = register(entries, "extract-animated-image", ffp, handleExtractAnimatedImage)
	entries = register(entries, "image-to-video", ffp, handleImageToVideo)
	entries = register(entries, "stitch-video", ffp, handleStitchVideo)
	entries = register(entries, "text-to-scrolling-video", ffp, handleTextToScrollingVideo)
	entries = register(entries, "segment-scenes", ffp, handleSegmentScenes)
	entries = register(entries, "semantic-segment", ffp, handleSemanticSegment)
	entries = register(entries, "transcode-video", ffp, handleTranscodeVideo)
	entries = register(entries, "martencode-video", ffp, handleMartencodeVideo)
	entries = register(entries, "remux-video", ffp, handleRemuxVideo)
	entries = register(entries, "enhance-video", ffp, func(ctx *core.ExecContext) (map[string]any, error) {
		return handleEnhanceVideo(ctx, "enhance-video")
	})
	entries = register(entries, "enhance-video-fast", ffp, func(ctx *core.ExecContext) (map[string]any, error) {
		return handleEnhanceVideo(ctx, "enhance-video-fast")
	})
	entries = register(entries, "enhance-video-generative", ffp, func(ctx *core.ExecContext) (map[string]any, error) {
		return handleEnhanceVideo(ctx, "enhance-video-generative")
	})
	entries = register(entries, "transcode-audio", ffp, handleTranscodeAudio)
	entries = register(entries, "detect-voice-activity", ffp, handleDetectVoiceActivity)
	entries = register(entries, "extract-frames", ffp, handleExtractFrames)

	// AI capabilities executed through the WorkBuddy-configured model (DeepSeek vision).
	entries = register(entries, "image-ocr", ffp, handleImageOCR)
	entries = register(entries, "video-ocr", ffp, handleVideoOCR)
	entries = register(entries, "evaluate-image-quality", ffp, handleEvaluateImageQuality)
	entries = register(entries, "assess-video-quality", ffp, handleAssessVideoQuality)
	entries = register(entries, "analyze-video-highlights", ffp, handleAnalyzeVideoHighlights)
	entries = register(entries, "analyze-video-storyline", ffp, handleAnalyzeVideoStoryline)
	entries = register(entries, "drama-script", ffp, handleDramaScript)
	entries = register(entries, "smart-crop-image", ffp, handleSmartCropImage)
	entries = register(entries, "face-blur-image", ffp, handleFaceBlurImage)
	entries = register(entries, "video-understand-router", ffp, handleVideoUnderstandRouter)
	entries = register(entries, "generate-highlights-movie", ffp, func(ctx *core.ExecContext) (map[string]any, error) {
		return handleGenerateHighlights(ctx, "generate-highlights-movie")
	})
	entries = register(entries, "generate-highlights-microdrama", ffp, func(ctx *core.ExecContext) (map[string]any, error) {
		return handleGenerateHighlights(ctx, "generate-highlights-microdrama")
	})
	entries = register(entries, "generate-highlights-minigame", ffp, func(ctx *core.ExecContext) (map[string]any, error) {
		return handleGenerateHighlights(ctx, "generate-highlights-minigame")
	})

	return entries
}
