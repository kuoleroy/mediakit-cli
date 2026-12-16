//go:build !mediakit_cloud_only

package manual

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"mediakit-cli/internal/local/core"
)

func encodeFilteredVideo(ctx *core.ExecContext, command string, filter string, outExt string, extra map[string]any) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	out, err := outputPath(ctx, command, outExt)
	if err != nil {
		return nil, err
	}
	args := []string{"-y", "-hide_banner"}
	if info.HasVideo {
		args = append(args, "-i", inputPath)
	} else {
		return nil, fmt.Errorf("输入不包含视频流")
	}
	complex := "[0:v]" + filter + "[outv]"
	args = append(args, "-filter_complex", complex, "-map", "[outv]")
	if info.HasAudio {
		args = append(args, "-map", "0:a:0", "-c:a", "aac", "-b:a", "128k")
	}
	args = append(args, h264EncodeArgs("2500k")...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return videoResult(out, extra), nil
}

func handleCropVideo(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	tlx, _, err := intParam(ctx.Params, "top_left_x")
	if err != nil {
		return nil, err
	}
	tly, _, err := intParam(ctx.Params, "top_left_y")
	if err != nil {
		return nil, err
	}
	brx, _, err := intParam(ctx.Params, "bottom_right_x")
	if err != nil {
		return nil, err
	}
	bry, _, err := intParam(ctx.Params, "bottom_right_y")
	if err != nil {
		return nil, err
	}
	if brx <= tlx || bry <= tly {
		return nil, fmt.Errorf("bottom_right_x 必须大于 top_left_x，bottom_right_y 必须大于 top_left_y")
	}
	w := info.Width
	h := info.Height
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("无法读取视频分辨率")
	}
	x1 := clampInt(tlx, 0, w-1)
	y1 := clampInt(tly, 0, h-1)
	x2 := clampInt(brx, 0, w)
	y2 := clampInt(bry, 0, h)
	cw := even(x2 - x1)
	ch := even(y2 - y1)
	if x1+cw > w {
		cw = even(w - x1)
	}
	if y1+ch > h {
		ch = even(h - y1)
	}
	if cw < 2 || ch < 2 {
		return nil, fmt.Errorf("裁剪区域无效")
	}
	return encodeFilteredVideo(ctx, "crop-video", fmt.Sprintf("crop=%d:%d:%d:%d", cw, ch, x1, y1), ".mp4", map[string]any{
		"crop_width":  cw,
		"crop_height": ch,
	})
}

func handleRotateVideo(ctx *core.ExecContext) (map[string]any, error) {
	direction, err := reqStr(ctx.Params, "rotate_direction")
	if err != nil {
		return nil, err
	}
	var filter string
	switch direction {
	case "rotate_left_90":
		filter = "transpose=2"
	case "rotate_right_90":
		filter = "transpose=1"
	case "rotate_180":
		filter = "transpose=1,transpose=1"
	default:
		return nil, fmt.Errorf("rotate_direction 仅支持 rotate_left_90、rotate_right_90、rotate_180")
	}
	return encodeFilteredVideo(ctx, "rotate-video", filter, ".mp4", map[string]any{"rotate_direction": direction})
}

func handleApplyVideoFilter(ctx *core.ExecContext) (map[string]any, error) {
	style, _ := strParam(ctx.Params, "filter_style")
	if style == "" {
		style = "spring"
	}
	filters := map[string]string{
		"spring":    "eq=saturation=1.15:brightness=0.03,colorbalance=bs=0.06:gm=0.03",
		"sunset":    "colorbalance=rs=0.12:gs=0.04:bs=-0.08,eq=saturation=1.1:contrast=1.03",
		"vivid":     "eq=saturation=1.35:contrast=1.08:brightness=0.02",
		"fair_skin": "eq=brightness=0.06:saturation=1.05:gamma=1.04,colorbalance=rs=0.03:gs=0.01",
		"food":      "eq=saturation=1.25:contrast=1.06:brightness=0.04,colorbalance=rs=0.05:ys=0.02",
	}
	filter, ok := filters[style]
	if !ok {
		return nil, fmt.Errorf("filter_style 不支持: %s", style)
	}
	return encodeFilteredVideo(ctx, "apply-video-filter", filter, ".mp4", map[string]any{"filter_style": style})
}

func handleApplyCameraMotion(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	if info.Width <= 0 || info.Height <= 0 {
		return nil, fmt.Errorf("无法读取视频分辨率")
	}
	duration := info.Duration
	start, err := floatParamDefault(ctx.Params, "start_time", 0)
	if err != nil {
		return nil, err
	}
	end, hasEnd, err := floatParam(ctx.Params, "end_time")
	if err != nil {
		return nil, err
	}
	if !hasEnd || end > duration || end <= 0 {
		end = duration
	}
	if start < 0 {
		start = 0
	}
	if end <= start {
		return nil, fmt.Errorf("end_time 必须大于 start_time")
	}
	style, _ := strParam(ctx.Params, "motion_style")
	if style == "" {
		style = "zoom"
	}
	S := formatFloat(start)
	E := formatFloat(end)
	window := fmt.Sprintf("between(t,%s,%s)", S, E)
	progress := fmt.Sprintf("if(%s,(t-%s)/(%s-%s),0)", window, S, E, S)
	w, h := even(info.Width), even(info.Height)
	var filter string
	switch style {
	case "zoom":
		filter = fmt.Sprintf("crop=w='iw/(1+0.18*%s)':h='ih/(1+0.18*%s)':x='(iw-ow)/2':y='(ih-oh)/2',scale=%d:%d", progress, progress, w, h)
	case "pan-zoom":
		z := fmt.Sprintf("(1+0.12*%s)", progress)
		filter = fmt.Sprintf("crop=w='iw/%s':h='ih/%s':x='(iw-ow)*%s':y='(ih-oh)/2',scale=%d:%d", z, z, progress, w, h)
	case "orbit-360":
		filter = fmt.Sprintf("rotate='if(%s,2*PI*(t-%s)/(%s-%s),0)':ow=%d:oh=%d:fillcolor=black", window, S, E, S, w, h)
	case "bounce":
		amp := h / 24
		filter = fmt.Sprintf("crop=w='iw/1.08':h='ih/1.08':x='(iw-ow)/2':y='(ih-oh)/2+%d*abs(sin(PI*(t-%s)*4/(%s-%s)))':enable='%s',scale=%d:%d", amp, S, E, S, window, w, h)
	default:
		return nil, fmt.Errorf("motion_style 不支持: %s", style)
	}
	return encodeFilteredVideo(ctx, "apply-camera-motion", filter, ".mp4", map[string]any{
		"motion_style": style,
		"start_time":   start,
		"end_time":     end,
	})
}

func handleExtractAnimatedImage(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	start, hasStart, err := floatParam(ctx.Params, "start_time")
	if err != nil {
		return nil, err
	}
	if !hasStart || start < 0 {
		start = 0
	}
	end, hasEnd, err := floatParam(ctx.Params, "end_time")
	if err != nil {
		return nil, err
	}
	if !hasEnd || end <= 0 {
		return nil, fmt.Errorf("end_time 是必填参数")
	}
	if end <= start {
		return nil, fmt.Errorf("end_time 必须大于 start_time")
	}
	duration := end - start
	if duration > 60 {
		duration = 60
	}
	if info.Duration > 0 && start+duration > info.Duration {
		duration = info.Duration - start
	}
	if duration <= 0 {
		return nil, fmt.Errorf("截取时间范围无效")
	}
	format, _ := strParam(ctx.Params, "output_format")
	if format == "" {
		format = "gif"
	}
	ext := ".gif"
	if format == "webp" {
		ext = ".webp"
	} else if format != "gif" {
		return nil, fmt.Errorf("output_format 仅支持 gif 或 webp")
	}
	out, err := outputPath(ctx, "extract-animated-image", ext)
	if err != nil {
		return nil, err
	}
	scaleExpr := "scale='if(gt(iw,ih),min(480,iw),-2)':'if(gt(iw,ih),-2,min(480,ih))'"
	args := []string{"-y", "-hide_banner", "-ss", formatFloat(start), "-t", formatFloat(duration), "-i", inputPath}
	if format == "gif" {
		filter := fmt.Sprintf("[0:v]fps=15,%s,split[a][b];[a]palettegen=stats_mode=diff[p];[b][p]paletteuse=dither=bayer[out]", scaleExpr)
		args = append(args, "-filter_complex", filter, "-map", "[out]")
	} else {
		args = append(args, "-vf", "fps=15,"+scaleExpr, "-c:v", "libwebp", "-loop", "0", "-quality", "80", "-compression_level", "4")
	}
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	result := map[string]any{
		"image_url": out,
		"duration":  math.Round(duration*1000) / 1000,
	}
	if info2, err := probeMedia(out); err == nil && info2.Height > 0 {
		short := info2.Height
		if info2.Width < info2.Height {
			short = info2.Width
		}
		result["resolution"] = resolutionFromShortSide(short)
	}
	return result, nil
}

func videoTransitionName(id string) string {
	switch id {
	case "1182359":
		return "fade"
	case "1182360":
		return "slideleft"
	case "1182358":
		return "slideright"
	case "1182365":
		return "wipeleft"
	case "1182367":
		return "circleopen"
	case "1182368":
		return "dissolve"
	case "1182369":
		return "pixelize"
	case "1182370":
		return "slideup"
	case "1182373":
		return "slidedown"
	case "1182374":
		return "wipeup"
	case "1182375":
		return "wipedown"
	case "1182378":
		return "radial"
	default:
		return "fade"
	}
}

func handleImageToVideo(ctx *core.ExecContext) (map[string]any, error) {
	images, ok, err := objectSliceParam(ctx.Params, "images")
	if err != nil {
		return nil, err
	}
	if !ok || len(images) == 0 {
		return nil, fmt.Errorf("images 至少需要 1 个图片对象")
	}
	if len(images) > 100 {
		return nil, fmt.Errorf("images 最多支持 100 个图片对象")
	}
	transitionIDs, _, _ := stringSliceParam(ctx.Params, "transitions")
	paths := make([]string, 0, len(images))
	durations := make([]float64, 0, len(images))
	animations := make([]map[string]any, 0, len(images))
	for _, item := range images {
		url, _ := strParam(item, "image_url")
		if url == "" {
			return nil, fmt.Errorf("images 中每一项都需要 image_url")
		}
		path, err := materializeValue(ctx, url)
		if err != nil {
			return nil, err
		}
		dur, ok, err := floatParam(item, "duration")
		if err != nil {
			return nil, err
		}
		if !ok || dur <= 0 {
			dur = 3
		}
		paths = append(paths, path)
		durations = append(durations, dur)
		animations = append(animations, item)
	}
	firstInfo, err := probeMedia(paths[0])
	if err != nil {
		return nil, err
	}
	canvasW, canvasH := even(firstInfo.Width), even(firstInfo.Height)
	if canvasW < 4 || canvasH < 4 {
		return nil, fmt.Errorf("无法读取首张图片尺寸")
	}
	out, err := outputPath(ctx, "image-to-video", ".mp4")
	if err != nil {
		return nil, err
	}
	const fps = 30
	args := []string{"-y", "-hide_banner"}
	for _, path := range paths {
		args = append(args, "-i", path)
	}
	segments := make([]string, 0, len(paths))
	filterParts := make([]string, 0, len(paths)*2)
	for i := range paths {
		dur := durations[i]
		frames := int(math.Round(dur * fps))
		if frames < 2 {
			frames = 2
		}
		animType, _ := strParam(animations[i], "animation_type")
		scaleW, scaleH := even(canvasW*6/5), even(canvasH*6/5)
		zoom := "1.0"
		xExpr := "iw/2-(iw/zoom/2)"
		yExpr := "ih/2-(ih/zoom/2)"
		switch animType {
		case "zoom_in":
			zoom = fmt.Sprintf("1+0.12*on/%d", frames)
		case "zoom_out":
			zoom = fmt.Sprintf("1.12-0.12*on/%d", frames)
		case "move_left":
			zoom = "1.12"
			xExpr = fmt.Sprintf("(iw-iw/zoom)*(1-on/%d)", frames)
		case "move_right":
			zoom = "1.12"
			xExpr = fmt.Sprintf("(iw-iw/zoom)*on/%d", frames)
		case "move_up":
			zoom = "1.12"
			yExpr = fmt.Sprintf("(ih-ih/zoom)*(1-on/%d)", frames)
		case "move_down":
			zoom = "1.12"
			yExpr = fmt.Sprintf("(ih-ih/zoom)*on/%d", frames)
		}
		chain := fmt.Sprintf(
			"[%d:v]scale=%d:%d:force_original_aspect_ratio=increase:flags=lanczos,crop=%d:%d,setsar=1,zoompan=z='%s':x='%s':y='%s':d=%d:s=%dx%d:fps=%d,format=yuv420p,trim=duration=%s,setpts=PTS-STARTPTS[s%d]",
			i, scaleW, scaleH, even(canvasW*6/5), even(canvasH*6/5),
			zoom, xExpr, yExpr, frames, canvasW, canvasH, fps, formatFloat(dur), i,
		)
		filterParts = append(filterParts, chain)
		segments = append(segments, fmt.Sprintf("[s%d]", i))
	}
	totalDuration := 0.0
	for _, d := range durations {
		totalDuration += d
	}
	if len(paths) == 1 {
		filterParts = append(filterParts, "[s0]null[outv]")
	} else if len(transitionIDs) > 0 {
		transDur := 0.5
		current := "s0"
		offset := durations[0] - transDur
		for i := 1; i < len(paths); i++ {
			tName := videoTransitionName(transitionIDs[(i-1)%len(transitionIDs)])
			next := fmt.Sprintf("x%d", i)
			if i == len(paths)-1 {
				next = "outv"
			}
			filterParts = append(filterParts, fmt.Sprintf("[%s][s%d]xfade=transition=%s:duration=%s:offset=%s[%s]", current, i, tName, formatFloat(transDur), formatFloat(math.Max(offset, 0)), next))
			offset += durations[i] - transDur
			current = next
		}
		totalDuration -= transDur * float64(len(paths)-1)
	} else {
		filterParts = append(filterParts, strings.Join(segments, "")+fmt.Sprintf("concat=n=%d:v=1:a=0[outv]", len(paths)))
	}
	args = append(args, "-filter_complex", strings.Join(filterParts, ";"), "-map", "[outv]")
	args = append(args, h264EncodeArgs("2500k")...)
	args = append(args, "-an", out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return videoResult(out, map[string]any{"duration": totalDuration}), nil
}

func handleStitchVideo(ctx *core.ExecContext) (map[string]any, error) {
	direction, err := reqStr(ctx.Params, "stitch_direction")
	if err != nil {
		return nil, err
	}
	if direction != "horizontal" && direction != "vertical" {
		return nil, fmt.Errorf("stitch_direction 仅支持 horizontal 或 vertical")
	}
	videos, ok, err := objectSliceParam(ctx.Params, "videos")
	if err != nil {
		return nil, err
	}
	if !ok || len(videos) < 2 || len(videos) > 3 {
		return nil, fmt.Errorf("videos 需要 2 至 3 个对象")
	}
	paths := make([]string, 0, len(videos))
	keepAudio := make([]bool, 0, len(videos))
	infos := make([]mediaProbe, 0, len(videos))
	for _, item := range videos {
		url, _ := strParam(item, "video_url")
		if url == "" {
			return nil, fmt.Errorf("videos 中每一项都需要 video_url")
		}
		path, err := materializeValue(ctx, url)
		if err != nil {
			return nil, err
		}
		info, err := probeMedia(path)
		if err != nil {
			return nil, err
		}
		keep, err := boolParam(item, "keep_audio", true)
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
		infos = append(infos, info)
		keepAudio = append(keepAudio, keep && info.HasAudio)
	}
	maxDur := 0.0
	for _, info := range infos {
		if info.Duration > maxDur {
			maxDur = info.Duration
		}
	}
	if maxDur <= 0 {
		maxDur = 1
	}
	targetW, targetH := even(infos[0].Width), even(infos[0].Height)
	out, err := outputPath(ctx, "stitch-video", ".mp4")
	if err != nil {
		return nil, err
	}
	args := []string{"-y", "-hide_banner"}
	for _, path := range paths {
		args = append(args, "-i", path)
	}
	parts := []string{}
	videoLabels := []string{}
	for i := 0; i < len(paths); i++ {
		var scaleExpr string
		if direction == "horizontal" {
			scaleExpr = fmt.Sprintf("scale=-2:%d:flags=lanczos", targetH)
		} else {
			scaleExpr = fmt.Sprintf("scale=%d:-2:flags=lanczos", targetW)
		}
		parts = append(parts, fmt.Sprintf("[%d:v]%s,setsar=1,fps=30,tpad=stop_mode=add:stop_duration=%s,trim=duration=%s[v%d]", i, scaleExpr, formatFloat(maxDur), formatFloat(maxDur), i))
		videoLabels = append(videoLabels, fmt.Sprintf("[v%d]", i))
	}
	stack := "hstack"
	if direction == "vertical" {
		stack = "vstack"
	}
	parts = append(parts, fmt.Sprintf("%s%s=inputs=%d[outv]", strings.Join(videoLabels, ""), stack, len(paths)))
	audioLabels := []string{}
	audioIdx := []int{}
	for i, keep := range keepAudio {
		if keep {
			parts = append(parts, fmt.Sprintf("[%d:a]aresample=async=1,apad=whole_dur=%s[a%d]", i, formatFloat(maxDur), i))
			audioLabels = append(audioLabels, fmt.Sprintf("[a%d]", i))
			audioIdx = append(audioIdx, i)
		}
	}
	hasAudioOut := len(audioLabels) > 0
	if hasAudioOut {
		if len(audioLabels) == 1 {
			parts = append(parts, fmt.Sprintf("%sanull[outa]", audioLabels[0]))
		} else {
			parts = append(parts, fmt.Sprintf("%samix=inputs=%d:duration=longest:dropout_transition=0[outa]", strings.Join(audioLabels, ""), len(audioLabels)))
		}
	}
	args = append(args, "-filter_complex", strings.Join(parts, ";"), "-map", "[outv]")
	if hasAudioOut {
		args = append(args, "-map", "[outa]", "-c:a", "aac", "-b:a", "128k")
	} else {
		args = append(args, "-an")
	}
	args = append(args, h264EncodeArgs("2500k")...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return videoResult(out, map[string]any{"stitch_direction": direction}), nil
}

func wrapTextLines(text string, maxUnits float64) []string {
	hardLines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	lines := []string{}
	for _, hard := range hardLines {
		if hard == "" {
			lines = append(lines, "")
			continue
		}
		var current strings.Builder
		units := 0.0
		for _, r := range hard {
			charUnits := 1.0
			if r < 128 {
				charUnits = 0.55
			}
			if units+charUnits > maxUnits && current.Len() > 0 {
				lines = append(lines, current.String())
				current.Reset()
				units = 0
			}
			current.WriteRune(r)
			units += charUnits
		}
		if current.Len() > 0 {
			lines = append(lines, current.String())
		}
	}
	if len(lines) == 0 {
		lines = append(lines, "")
	}
	return lines
}

func handleTextToScrollingVideo(ctx *core.ExecContext) (map[string]any, error) {
	text, err := reqStr(ctx.Params, "text")
	if err != nil {
		return nil, err
	}
	imagePath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	resolution, _ := strParam(ctx.Params, "resolution")
	if resolution == "" {
		resolution = "720p"
	}
	var width, height int
	switch resolution {
	case "360p":
		width, height = 360, 640
	case "480p":
		width, height = 480, 854
	case "1080p":
		width, height = 1080, 1920
	default:
		resolution = "720p"
		width, height = 720, 1280
	}
	fontColor, _ := strParam(ctx.Params, "font_color")
	if fontColor == "" {
		fontColor = "#1F1F1FFF"
	}
	color6 := strings.TrimPrefix(strings.TrimSpace(fontColor), "#")
	alpha := 1.0
	if len(color6) == 8 {
		if a, err := strconv.ParseUint(color6[6:8], 16, 8); err == nil {
			alpha = float64(a) / 255.0
		}
		color6 = color6[:6]
	}
	if len(color6) != 6 {
		color6 = "1F1F1F"
	}
	rollDur, err := floatParamDefault(ctx.Params, "single_roll_duration", 3)
	if err != nil {
		return nil, err
	}
	if rollDur < 0.5 || rollDur > 60 {
		return nil, fmt.Errorf("single_roll_duration 取值范围为 0.5 到 60")
	}
	startHold, err := floatParamDefault(ctx.Params, "start_hold_duration", 2)
	if err != nil {
		return nil, err
	}
	endHold, err := floatParamDefault(ctx.Params, "end_hold_duration", 2)
	if err != nil {
		return nil, err
	}
	fontSize := int(math.Round(float64(height) * 36.0 / 1280.0))
	if fontSize < 12 {
		fontSize = 12
	}
	padding := width * 6 / 100
	maxUnits := float64(width-2*padding) / float64(fontSize)
	lines := wrapTextLines(text, maxUnits)
	lineHeight := int(math.Round(float64(fontSize) * 1.45))
	screenLines := maxInt((height*80/100)/lineHeight, 1)
	pages := [][]string{}
	for i := 0; i < len(lines); i += screenLines {
		end := i + screenLines
		if end > len(lines) {
			end = len(lines)
		}
		pages = append(pages, lines[i:end])
	}
	if len(pages) == 0 {
		pages = append(pages, []string{""})
	}
	totalDuration := startHold + float64(len(pages))*rollDur + endHold
	fontFile := findFontFile()
	fontOpt := ""
	if fontFile != "" {
		fontOpt = fmt.Sprintf(":fontfile='%s'", filterPath(fontFile))
	}
	fontColorExpr := fmt.Sprintf("0x%s@%s", color6, formatFloat(alpha))
	filterParts := []string{fmt.Sprintf("[0:v]scale=%d:%d:force_original_aspect_ratio=increase:flags=lanczos,crop=%d:%d,setsar=1,fps=30[bg]", width, height, width, height)}
	prev := "bg"
	for idx, page := range pages {
		pageStart := startHold + float64(idx)*rollDur
		pageEnd := pageStart + rollDur
		textFile, err := writeTempText(ctx, fmt.Sprintf("scroll-%d", idx), strings.Join(page, "\n"))
		if err != nil {
			return nil, err
		}
		outLabel := fmt.Sprintf("v%d", idx)
		// y starts below bottom (H) and scrolls to above top (-th).
		yExpr := fmt.Sprintf("H-(t-%s)*((H+th)/%s)", formatFloat(pageStart), formatFloat(rollDur))
		filterParts = append(filterParts, fmt.Sprintf("[%s]drawtext=textfile='%s'%s:fontsize=%d:fontcolor=%s:line_spacing=%d:x=%d:y='%s':enable='between(t,%s,%s)'[%s]",
			prev, filterPath(textFile), fontOpt, fontSize, fontColorExpr, lineHeight-fontSize, padding, yExpr, formatFloat(pageStart), formatFloat(pageEnd), outLabel))
		prev = outLabel
	}
	args := []string{"-y", "-hide_banner", "-loop", "1", "-t", formatFloat(totalDuration), "-i", imagePath}
	audioPath := ""
	if audioURL, ok := strParam(ctx.Params, "audio_url"); ok {
		audioPath, err = materializeValue(ctx, audioURL)
		if err != nil {
			return nil, err
		}
		args = append(args, "-stream_loop", "-1", "-i", audioPath)
	}
	out, err := outputPath(ctx, "text-to-scrolling-video", ".mp4")
	if err != nil {
		return nil, err
	}
	args = append(args, "-filter_complex", strings.Join(filterParts, ";"), "-map", "["+prev+"]")
	if audioPath != "" {
		args = append(args, "-map", "1:a:0", "-c:a", "aac", "-b:a", "128k")
	} else {
		args = append(args, "-an")
	}
	args = append(args, h264EncodeArgs("2500k")...)
	args = append(args, "-t", formatFloat(totalDuration), out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return videoResult(out, map[string]any{"duration": totalDuration, "resolution": resolution}), nil
}

var showinfoTimePattern = regexp.MustCompile(`pts_time:([0-9]+\.?[0-9]*)`)

func detectSceneTimes(inputPath string, sceneThreshold float64, limit int) ([]float64, error) {
	output, err := core.RunFFmpeg(
		"-y", "-hide_banner", "-i", inputPath,
		"-vf", fmt.Sprintf("select='gt(scene,%s)',showinfo", formatFloat(sceneThreshold)),
		"-an", "-f", "null", "-",
	)
	if err != nil {
		return nil, err
	}
	matches := showinfoTimePattern.FindAllStringSubmatch(string(output), -1)
	times := make([]float64, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		if value, err := strconv.ParseFloat(m[1], 64); err == nil && value > 0 {
			times = append(times, value)
		}
	}
	sort.Float64s(times)
	if limit > 0 && len(times) > limit {
		times = times[:limit]
	}
	return times, nil
}

func handleSegmentScenes(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	duration := info.Duration
	if duration <= 0 {
		return nil, fmt.Errorf("无法读取视频时长")
	}
	minDur, err := floatParamDefault(ctx.Params, "min_duration", 3)
	if err != nil {
		return nil, err
	}
	maxDur, err := floatParamDefault(ctx.Params, "max_duration", 30)
	if err != nil {
		return nil, err
	}
	if minDur < 0 {
		minDur = 0
	}
	if maxDur <= 0 {
		maxDur = 30
	}
	if minDur > maxDur {
		return nil, fmt.Errorf("min_duration 必须小于或等于 max_duration")
	}
	threshold, _ := floatParamDefault(ctx.Params, "segment_threshold", 50)
	if threshold < 0 {
		threshold = 0
	}
	if threshold >= 100 {
		threshold = 99
	}
	sceneThreshold := 0.05 + (threshold/100.0)*0.9
	returnVideos, err := boolParam(ctx.Params, "return_segment_videos", true)
	if err != nil {
		return nil, err
	}
	_ = returnVideos
	sceneTimes, err := detectSceneTimes(inputPath, sceneThreshold, 2000)
	if err != nil {
		return nil, err
	}
	segments := buildSegments(duration, sceneTimes, minDur, maxDur)
	resultSegments := []any{}
	for i, seg := range segments {
		item := map[string]any{
			"start_time": round3(seg[0]),
			"end_time":   round3(seg[1]),
		}
		if returnVideos {
			ext := filepath.Ext(inputPath)
			if ext == "" {
				ext = ".mp4"
			}
			out, err := outputPath(ctx, fmt.Sprintf("segment-scenes-%02d", i+1), ".mp4")
			if err != nil {
				return nil, err
			}
			clipArgs := []string{"-y", "-hide_banner", "-ss", formatFloat(seg[0]), "-i", inputPath, "-t", formatFloat(seg[1] - seg[0])}
			clipArgs = append(clipArgs, h264EncodeArgs("2500k")...)
			if info.HasAudio {
				clipArgs = append(clipArgs, "-c:a", "aac", "-b:a", "128k")
			} else {
				clipArgs = append(clipArgs, "-an")
			}
			clipArgs = append(clipArgs, out)
			if _, err := core.RunFFmpeg(clipArgs...); err != nil {
				return nil, err
			}
			item["segment_video_url"] = out
		}
		resultSegments = append(resultSegments, item)
	}
	return map[string]any{
		"duration": duration,
		"segments": resultSegments,
	}, nil
}

func round3(value float64) float64 {
	return math.Round(value*1000) / 1000
}

func buildSegments(duration float64, boundaries []float64, minDur, maxDur float64) [][2]float64 {
	points := []float64{0}
	for _, b := range boundaries {
		if b > points[len(points)-1]+0.05 && b < duration-0.05 {
			points = append(points, b)
		}
	}
	points = append(points, duration)
	raw := [][2]float64{}
	for i := 0; i < len(points)-1; i++ {
		raw = append(raw, [2]float64{points[i], points[i+1]})
	}
	// Merge segments shorter than minDur with the previous one.
	merged := [][2]float64{}
	for _, seg := range raw {
		if len(merged) > 0 && seg[1]-seg[0] < minDur {
			merged[len(merged)-1][1] = seg[1]
			continue
		}
		if len(merged) > 0 && merged[len(merged)-1][1]-merged[len(merged)-1][0] < minDur {
			merged[len(merged)-1][1] = seg[1]
			continue
		}
		merged = append(merged, seg)
	}
	if len(merged) > 1 && merged[0][1]-merged[0][0] < minDur {
		merged[1][0] = merged[0][0]
		merged = merged[1:]
	}
	// Split segments longer than maxDur evenly.
	final := [][2]float64{}
	for _, seg := range merged {
		length := seg[1] - seg[0]
		if length <= maxDur || maxDur <= 0 {
			final = append(final, seg)
			continue
		}
		parts := int(math.Ceil(length / maxDur))
		partLen := length / float64(parts)
		for i := 0; i < parts; i++ {
			start := seg[0] + float64(i)*partLen
			end := start + partLen
			if i == parts-1 {
				end = seg[1]
			}
			final = append(final, [2]float64{start, end})
		}
	}
	return final
}

func handleSemanticSegment(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	duration := info.Duration
	if duration <= 0 {
		return nil, fmt.Errorf("无法读取视频时长")
	}
	minDur, err := floatParamDefault(ctx.Params, "min_duration", 3)
	if err != nil {
		return nil, err
	}
	maxDur, err := floatParamDefault(ctx.Params, "max_duration", 30)
	if err != nil {
		return nil, err
	}
	shift, _ := floatParamDefault(ctx.Params, "max_shift_tolerance", 0)
	if maxDur <= 0 {
		maxDur = 30
	}
	if minDur > maxDur {
		return nil, fmt.Errorf("min_duration 必须小于或等于 max_duration")
	}
	_ = shift
	sceneTimes, err := detectSceneTimes(inputPath, 0.28, 4000)
	if err != nil {
		return nil, err
	}
	segments := buildSegments(duration, sceneTimes, minDur, maxDur)
	segmentItems := make([]map[string]any, 0, len(segments))
	segmentsOut := make([]any, 0, len(segments))
	for i, seg := range segments {
		item := map[string]any{
			"index":      i,
			"start_time": round3(seg[0]),
			"end_time":   round3(seg[1]),
			"start_ms":   int64(math.Round(seg[0] * 1000)),
			"end_ms":     int64(math.Round(seg[1] * 1000)),
		}
		segmentItems = append(segmentItems, item)
		segmentsOut = append(segmentsOut, item)
	}
	payload := map[string]any{
		"source":        inputPath,
		"duration_ms":   int64(math.Round(duration * 1000)),
		"duration":      duration,
		"has_audio":     info.HasAudio,
		"segment_count": len(segmentItems),
		"segments":      segmentsOut,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	out, err := outputPath(ctx, "semantic-segment", ".json.gz")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(out, buf.Bytes(), 0o644); err != nil {
		return nil, err
	}
	return map[string]any{
		"duration":      duration,
		"segment_count": len(segmentItems),
		"result_url":    out,
	}, nil
}

func encoderAvailable(name string) bool {
	output, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").CombinedOutput()
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(output)), strings.ToLower(name))
}

func normalizeContainerFormat(value string) (string, string) {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "FLV":
		return "FLV", ".flv"
	case "MPEGTS", "TS":
		return "MPEGTS", ".ts"
	default:
		return "MP4", ".mp4"
	}
}

func metadataArgs(params map[string]any) []string {
	args := []string{}
	if items, ok, err := objectSliceParam(params, "metadata_add_tags"); err == nil && ok {
		for _, item := range items {
			key, _ := strParam(item, "key")
			value, _ := strParam(item, "value")
			if key != "" {
				args = append(args, "-metadata", key+"="+value)
			}
		}
	}
	return args
}

func transcodeVideoCommon(ctx *core.ExecContext, command string, defaultCrf int) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	container, _ := strParam(ctx.Params, "container_format")
	containerFormat, ext := normalizeContainerFormat(container)
	videoParams, ok, err := objectParam(ctx.Params, "video")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("video 是必填参数")
	}
	audioParams, hasAudioParams, err := objectParam(ctx.Params, "audio")
	if err != nil {
		return nil, err
	}
	codec := "h264"
	if value, ok := strParam(videoParams, "codec"); ok {
		codec = strings.ToLower(value)
	}
	videoEncoder := "libx264"
	outputCodec := "h264"
	if codec == "h265" || codec == "hevc" {
		if encoderAvailable("libx265") {
			videoEncoder = "libx265"
			outputCodec = "h265"
		} else {
			return nil, fmt.Errorf("本地 ffmpeg 缺少 libx265 编码器，h265 转码无法在本地完成")
		}
	}
	bitrateMode, _ := strParam(videoParams, "bitrate_mode")
	if bitrateMode == "" {
		bitrateMode = "crf"
	}
	crf, err := floatParamDefault(videoParams, "bitrate_crf", float64(defaultCrf))
	if err != nil {
		return nil, err
	}
	bitrateKbps, err := floatParamDefault(videoParams, "bitrate_kbps", 2000)
	if err != nil {
		return nil, err
	}
	out, err := outputPath(ctx, command, ext)
	if err != nil {
		return nil, err
	}
	args := []string{"-y", "-hide_banner", "-i", inputPath, "-map", "0:v:0"}
	if info.HasAudio {
		args = append(args, "-map", "0:a:0?")
	}
	switch bitrateMode {
	case "abr":
		args = append(args, "-c:v", videoEncoder, "-b:v", fmt.Sprintf("%dk", int(bitrateKbps)), "-maxrate", fmt.Sprintf("%dk", int(bitrateKbps*5/4)), "-bufsize", fmt.Sprintf("%dk", int(bitrateKbps*2)))
	case "cbr":
		args = append(args, "-c:v", videoEncoder, "-b:v", fmt.Sprintf("%dk", int(bitrateKbps)), "-minrate", fmt.Sprintf("%dk", int(bitrateKbps)), "-maxrate", fmt.Sprintf("%dk", int(bitrateKbps)), "-bufsize", fmt.Sprintf("%dk", int(bitrateKbps)))
	default:
		args = append(args, "-c:v", videoEncoder, "-crf", formatFloat(crf), "-maxrate", fmt.Sprintf("%dk", int(bitrateKbps)), "-bufsize", fmt.Sprintf("%dk", int(bitrateKbps*2)))
	}
	args = append(args, "-preset", "veryfast", "-pix_fmt", "yuv420p")
	width, hasW, _ := intParam(videoParams, "width")
	height, hasH, _ := intParam(videoParams, "height")
	if hasW && hasH && width > 0 && height > 0 {
		args = append(args, "-vf", fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease:flags=lanczos", even(width), even(height)))
	}
	fps, hasFps, _ := intParam(videoParams, "fps")
	if hasFps && fps > 0 {
		fpsMode, _ := strParam(videoParams, "fps_mode")
		if fpsMode == "" {
			fpsMode = "cfr"
		}
		args = append(args, "-r", strconv.Itoa(fps), "-fps_mode", fpsMode)
	}
	if info.HasAudio {
		audioBitrate := 128
		sampleRate := 0
		channels := 0
		if hasAudioParams {
			if value, ok, _ := intParam(audioParams, "bitrate_kbps"); ok && value > 0 {
				audioBitrate = value
			}
			if value, ok, _ := intParam(audioParams, "sample_rate"); ok && value > 0 {
				sampleRate = value
			}
			if value, ok, _ := intParam(audioParams, "channels"); ok && value > 0 {
				channels = value
			}
		}
		args = append(args, "-c:a", "aac", "-b:a", fmt.Sprintf("%dk", audioBitrate))
		if sampleRate > 0 {
			args = append(args, "-ar", strconv.Itoa(sampleRate))
		}
		if channels > 0 {
			args = append(args, "-ac", strconv.Itoa(channels))
		}
	}
	if containerFormat == "FLV" || containerFormat == "MPEGTS" {
		args = append(args, "-f", map[string]string{"FLV": "flv", "MPEGTS": "mpegts"}[containerFormat])
	} else {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, metadataArgs(ctx.Params)...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return videoResult(out, map[string]any{"video_codec": outputCodec}), nil
}

func handleTranscodeVideo(ctx *core.ExecContext) (map[string]any, error) {
	return transcodeVideoCommon(ctx, "transcode-video", 25)
}

func handleMartencodeVideo(ctx *core.ExecContext) (map[string]any, error) {
	return transcodeVideoCommon(ctx, "martencode-video", 24)
}

func handleRemuxVideo(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	container, err := reqStr(ctx.Params, "container_format")
	if err != nil {
		return nil, fmt.Errorf("container_format 是必填参数")
	}
	containerFormat, ext := normalizeContainerFormat(container)
	out, err := outputPath(ctx, "remux-video", ext)
	if err != nil {
		return nil, err
	}
	args := []string{"-y", "-hide_banner", "-i", inputPath, "-map", "0:v:0", "-map", "0:a:0?", "-c", "copy"}
	if containerFormat == "FLV" || containerFormat == "MPEGTS" {
		args = append(args, "-f", map[string]string{"FLV": "flv", "MPEGTS": "mpegts"}[containerFormat])
	}
	args = append(args, metadataArgs(ctx.Params)...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return videoResult(out, nil), nil
}

func resolveTargetShortSide(resolution string) int {
	switch strings.ToLower(strings.TrimSpace(resolution)) {
	case "240p":
		return 240
	case "360p":
		return 360
	case "480p":
		return 480
	case "540p":
		return 540
	case "1080p":
		return 1080
	case "2k":
		return 1440
	case "4k":
		return 2160
	case "720p":
		return 720
	default:
		return 0
	}
}

func handleEnhanceVideo(ctx *core.ExecContext, command string) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	resolution, _ := strParam(ctx.Params, "resolution")
	targetShort := resolveTargetShortSide(resolution)
	if limit, ok, _ := intParam(ctx.Params, "resolution_limit"); ok && limit > 0 && targetShort > limit {
		targetShort = limit
	}
	filters := []string{}
	if targetShort > 0 {
		targetShort = even(targetShort)
		// Scale so the short side reaches targetShort without upscaling beyond it.
		filters = append(filters, fmt.Sprintf("scale='if(gte(iw,ih),-2,%d)':'if(gte(iw,ih),%d,-2)':flags=lanczos", targetShort, targetShort))
	}
	if command == "enhance-video-generative" {
		filters = append(filters, "hqdn3d=1.2:1.2:2.5:2.5", "unsharp=5:5:1.0:5:5:0", "eq=contrast=1.05:saturation=1.06")
	} else if command == "enhance-video" {
		filters = append(filters, "hqdn3d=1.5:1.5:3:3", "unsharp=5:5:0.8:5:5:0", "eq=contrast=1.03:saturation=1.04")
	} else {
		filters = append(filters, "unsharp=3:3:0.6:3:3:0", "eq=contrast=1.02:saturation=1.03")
	}
	out, err := outputPath(ctx, command, ".mp4")
	if err != nil {
		return nil, err
	}
	args := []string{"-y", "-hide_banner", "-i", inputPath, "-filter_complex", "[0:v]" + strings.Join(filters, ",") + "[outv]", "-map", "[outv]"}
	fps, hasFps, _ := intParam(ctx.Params, "fps")
	if hasFps && fps > 0 {
		args = append(args, "-r", strconv.Itoa(fps))
	}
	bitrate := "3000k"
	if kbps, ok, _ := intParam(ctx.Params, "bitrate"); ok && kbps > 0 {
		bitrate = fmt.Sprintf("%dk", kbps)
	}
	args = append(args, h264EncodeArgs(bitrate)...)
	if info.HasAudio {
		args = append(args, "-map", "0:a:0", "-c:a", "aac", "-b:a", "128k")
	} else {
		args = append(args, "-an")
	}
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	result := videoResult(out, map[string]any{"enhance_mode": "local"})
	if hasFps && fps > 0 {
		result["fps"] = fps
	}
	return result, nil
}

func handleTranscodeAudio(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "audio_url")
	if err != nil {
		return nil, err
	}
	container, _ := strParam(ctx.Params, "container_format")
	if container == "" {
		container = "MP3"
	}
	audioParams, hasAudioParams, err := objectParam(ctx.Params, "audio")
	if err != nil {
		return nil, err
	}
	var ext, codec string
	switch strings.ToUpper(container) {
	case "M4A":
		ext, codec = ".m4a", "aac"
	case "OGG":
		ext, codec = ".ogg", "libopus"
	default:
		ext, codec = ".mp3", "libmp3lame"
	}
	if codec == "libopus" && !encoderAvailable("libopus") {
		return nil, fmt.Errorf("本地 ffmpeg 缺少 libopus 编码器，OGG 转码无法在本地完成")
	}
	bitrate := 128
	sampleRate := 0
	channels := 0
	if hasAudioParams {
		if v, ok, _ := intParam(audioParams, "bitrate_kbps"); ok && v > 0 {
			bitrate = v
		}
		if v, ok, _ := intParam(audioParams, "sample_rate"); ok && v > 0 {
			sampleRate = v
		}
		if v, ok, _ := intParam(audioParams, "channels"); ok && v > 0 {
			channels = v
		}
	}
	out, err := outputPath(ctx, "transcode-audio", ext)
	if err != nil {
		return nil, err
	}
	args := []string{"-y", "-hide_banner", "-i", inputPath, "-vn", "-map", "0:a:0", "-c:a", codec, "-b:a", fmt.Sprintf("%dk", bitrate)}
	if sampleRate > 0 {
		args = append(args, "-ar", strconv.Itoa(sampleRate))
	}
	if channels > 0 {
		args = append(args, "-ac", strconv.Itoa(channels))
	}
	args = append(args, metadataArgs(ctx.Params)...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return audioResult(out, nil), nil
}

var silenceStartPattern = regexp.MustCompile(`silence_start: ([0-9.]+)`)
var silenceEndPattern = regexp.MustCompile(`silence_end: ([0-9.]+)`)

func handleDetectVoiceActivity(ctx *core.ExecContext) (map[string]any, error) {
	inputKey := "audio_url"
	if _, ok := strParam(ctx.Params, inputKey); !ok {
		inputKey = "video_url"
	}
	inputPath, _, err := materialize(ctx, inputKey)
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	duration := info.Duration
	if duration <= 0 {
		return nil, fmt.Errorf("无法读取媒体时长")
	}
	output, err := core.RunFFmpeg(
		"-y", "-hide_banner", "-i", inputPath, "-vn",
		"-af", "silencedetect=noise=-35dB:d=0.35",
		"-f", "null", "-",
	)
	if err != nil {
		return nil, err
	}
	text := string(output)
	starts := silenceStartPattern.FindAllStringSubmatch(text, -1)
	ends := silenceEndPattern.FindAllStringSubmatch(text, -1)
	silences := [][2]float64{}
	for i, m := range starts {
		s, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			continue
		}
		e := duration
		if i < len(ends) {
			if parsed, err := strconv.ParseFloat(ends[i][1], 64); err == nil {
				e = parsed
			}
		}
		if e > s {
			silences = append(silences, [2]float64{s, e})
		}
	}
	voice := [][2]float64{}
	cursor := 0.0
	for _, sil := range silences {
		if sil[0] > cursor+0.05 {
			voice = append(voice, [2]float64{cursor, sil[0]})
		}
		if sil[1] > cursor {
			cursor = sil[1]
		}
	}
	if duration > cursor+0.05 {
		voice = append(voice, [2]float64{cursor, duration})
	}
	segments := []any{}
	for _, seg := range voice {
		if seg[1]-seg[0] < 0.1 {
			continue
		}
		segments = append(segments, map[string]any{
			"start_time": math.Round(seg[0]*100)/100,
			"end_time":   math.Round(seg[1]*100)/100,
		})
	}
	return map[string]any{
		"duration":       duration,
		"segment_count":  len(segments),
		"voice_segments": segments,
	}, nil
}

func handleExtractFrames(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	duration := info.Duration
	if duration <= 0 {
		return nil, fmt.Errorf("无法读取视频时长")
	}
	snapshotType, _ := strParam(ctx.Params, "snapshot_type")
	if snapshotType == "" {
		snapshotType = "TimeInterval"
	}
	limit, hasLimit, _ := intParam(ctx.Params, "snapshot_limit")
	if !hasLimit || limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	times := []float64{}
	switch snapshotType {
	case "SpecifiedTime":
		items, ok, err := floatListParam(ctx.Params, "specified_time")
		if err != nil {
			return nil, err
		}
		if !ok || len(items) == 0 {
			return nil, fmt.Errorf("SpecifiedTime 需要 specified_time")
		}
		for _, t := range items {
			if t < 0 {
				continue
			}
			if t >= duration {
				t = math.Max(duration-0.05, 0)
			}
			times = append(times, t)
		}
		if len(times) > limit {
			times = times[:limit]
		}
	case "SpecifiedFrames":
		items, ok, err := floatListParam(ctx.Params, "specified_frames")
		if err != nil {
			return nil, err
		}
		if !ok || len(items) == 0 {
			return nil, fmt.Errorf("SpecifiedFrames 需要 specified_frames")
		}
		for _, f := range items {
			if f == 0 {
				times = append(times, 0)
			} else if f < 0 {
				times = append(times, math.Max(duration-0.05, 0))
			}
		}
	case "SceneChange":
		threshold, _ := floatParamDefault(ctx.Params, "scene_change_threshold", 0.1)
		if threshold <= 0 || threshold >= 1 {
			threshold = 0.1
		}
		sceneTimes, err := detectSceneTimes(inputPath, threshold, limit)
		if err != nil {
			return nil, err
		}
		times = append(times, 0)
		for _, t := range sceneTimes {
			if limit > 0 && len(times) >= limit {
				break
			}
			times = append(times, t)
		}
	default: // TimeInterval
		interval, err := floatParamDefault(ctx.Params, "time_interval", 1)
		if err != nil {
			return nil, err
		}
		if interval < 0.001 {
			return nil, fmt.Errorf("time_interval 必须大于 0.001")
		}
		for t := 0.0; t < duration && len(times) < limit; t += interval {
			times = append(times, t)
		}
		if len(times) == 0 {
			times = append(times, 0)
		}
	}
	if len(times) == 0 {
		return map[string]any{"snapshot_count": 0, "snapshots": []any{}}, nil
	}
	scaleLong, _, _ := intParam(ctx.Params, "scale_long")
	scaleShort, _, _ := intParam(ctx.Params, "scale_short")
	filters := []string{}
	if scaleLong > 0 && scaleShort > 0 {
		filters = append(filters, fmt.Sprintf("scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease:flags=lanczos", scaleLong, scaleShort))
	} else if scaleLong > 0 {
		filters = append(filters, fmt.Sprintf("scale='if(gt(iw,ih),min(%d,iw),-2)':'if(gt(iw,ih),-2,min(%d,ih))':flags=lanczos", scaleLong, scaleLong))
	} else if scaleShort > 0 {
		filters = append(filters, fmt.Sprintf("scale='if(gt(iw,ih),-2,min(%d,iw))':'if(gt(iw,ih),min(%d,ih),-2)':flags=lanczos", scaleShort, scaleShort))
	}
	sprite, _ := boolParam(ctx.Params, "enable_sprite", false)
	outputDir := ctx.OutputDir
	if outputDir == "" {
		outputDir = ctx.TempDir
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return nil, err
	}
	prefix := fmt.Sprintf("frame-%d", os.Getpid())
	base := extractInputBaseName(ctx.Params)
	if base != "" {
		prefix = base + "-frame"
	}
	prefix = fmt.Sprintf("%s-%d", prefix, len(times))
	framePaths := []string{}
	frameTimes := []float64{}
	for i, t := range times {
		framePath := filepath.Join(outputDir, fmt.Sprintf("%s-%03d.jpg", prefix, i+1))
		args := []string{"-y", "-hide_banner", "-ss", formatFloat(t), "-i", inputPath, "-frames:v", "1", "-q:v", "2"}
		if len(filters) > 0 {
			args = append(args, "-vf", strings.Join(filters, ","))
		}
		args = append(args, framePath)
		if _, err := core.RunFFmpeg(args...); err != nil {
			continue
		}
		framePaths = append(framePaths, framePath)
		frameTimes = append(frameTimes, t)
	}
	if len(framePaths) == 0 {
		return map[string]any{"snapshot_count": 0, "snapshots": []any{}}, nil
	}
	if sprite {
		cols, _ := intParamDefault(ctx.Params, "sprite_cols", 10)
		rows, _ := intParamDefault(ctx.Params, "sprite_rows", 10)
		if cols < 1 {
			cols = 1
		}
		if rows < 1 {
			rows = 1
		}
		needed := (len(framePaths) + cols - 1) / cols
		if needed > 0 && needed < rows {
			rows = needed
		}
		spriteOut, err := outputPath(ctx, "extract-frames-sprite", ".jpg")
		if err != nil {
			return nil, err
		}
		pattern := filepath.Join(outputDir, prefix+"-%03d.jpg")
		tileFilter := fmt.Sprintf("tile=%dx%d", cols, rows)
		args := []string{"-y", "-hide_banner", "-start_number", "1", "-i", pattern, "-frames:v", "1", "-vf", tileFilter, "-q:v", "2", spriteOut}
		if _, err := core.RunFFmpeg(args...); err != nil {
			return nil, err
		}
		return map[string]any{
			"snapshot_count": len(framePaths),
			"snapshots":      []any{map[string]any{"image_url": spriteOut}},
		}, nil
	}
	snapshots := make([]any, 0, len(framePaths))
	for i, path := range framePaths {
		snapshots = append(snapshots, map[string]any{
			"image_url": path,
			"time":      round3(frameTimes[i]),
		})
	}
	return map[string]any{
		"snapshot_count": len(snapshots),
		"snapshots":      snapshots,
	}, nil
}

func floatListParam(params map[string]any, key string) ([]float64, bool, error) {
	value, ok := params[key]
	if !ok || value == nil {
		return nil, false, nil
	}
	var raw any = value
	if text, ok := value.(string); ok {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return nil, false, nil
		}
		if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
			// comma separated
			parts := strings.Split(trimmed, ",")
			out := []float64{}
			for _, part := range parts {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(part), 64); err == nil {
					out = append(out, parsed)
				}
			}
			return out, len(out) > 0, nil
		}
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, false, fmt.Errorf("%s 必须是数字数组", key)
	}
	out := make([]float64, 0, len(items))
	for _, item := range items {
		switch typed := item.(type) {
		case float64:
			out = append(out, typed)
		case int:
			out = append(out, float64(typed))
		case int64:
			out = append(out, float64(typed))
		case json.Number:
			if parsed, err := typed.Float64(); err == nil {
				out = append(out, parsed)
			}
		}
	}
	return out, true, nil
}
