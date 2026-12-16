//go:build !mediakit_cloud_only

package manual

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mediakit-cli/internal/local/core"
)

type localHandler func(ctx *core.ExecContext) (map[string]any, error)

func runSimpleImageFilter(
	ctx *core.ExecContext,
	command string,
	filter string,
	outputFormatKey string,
	quality int,
	hasQuality bool,
) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	format := "original"
	if outputFormatKey != "" {
		if value, ok := strParam(ctx.Params, outputFormatKey); ok {
			format = value
		}
	}
	out, err := outputPath(ctx, command, imageFormatExt(format, inputPath))
	if err != nil {
		return nil, err
	}
	args := []string{"-y", "-hide_banner", "-i", inputPath, "-vf", filter}
	args = append(args, imageEncodeArgs(out, quality, hasQuality)...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return imageResult(out), nil
}

func handleAdjustImageColor(ctx *core.ExecContext) (map[string]any, error) {
	adjustType, err := reqStr(ctx.Params, "adjust_type")
	if err != nil {
		return nil, err
	}
	var filter string
	switch adjustType {
	case "increase_brightness":
		filter = "eq=brightness=0.12"
	case "decrease_brightness":
		filter = "eq=brightness=-0.12"
	case "increase_contrast":
		filter = "eq=contrast=1.25"
	case "decrease_contrast":
		filter = "eq=contrast=0.78"
	case "increase_saturation":
		filter = "eq=saturation=1.35"
	case "decrease_saturation":
		filter = "eq=saturation=0.68"
	default:
		return nil, fmt.Errorf("adjust_type 不支持: %s", adjustType)
	}
	return runSimpleImageFilter(ctx, "adjust-image-color", filter, "output_format", 0, false)
}

func handleFlipImage(ctx *core.ExecContext) (map[string]any, error) {
	flipType, err := reqStr(ctx.Params, "flip_type")
	if err != nil {
		return nil, err
	}
	var filter string
	switch flipType {
	case "horizontal":
		filter = "hflip"
	case "vertical":
		filter = "vflip"
	default:
		return nil, fmt.Errorf("flip_type 仅支持 horizontal 或 vertical")
	}
	return runSimpleImageFilter(ctx, "flip-image", filter, "output_format", 0, false)
}

func handleInvertImage(ctx *core.ExecContext) (map[string]any, error) {
	return runSimpleImageFilter(ctx, "invert-image", "negate", "output_format", 0, false)
}

func handleGaussianBlurImage(ctx *core.ExecContext) (map[string]any, error) {
	strength, err := intParamDefault(ctx.Params, "blur_strength", 10)
	if err != nil {
		return nil, err
	}
	if strength < 1 || strength > 100 {
		return nil, fmt.Errorf("blur_strength 取值范围为 1 到 100")
	}
	sigma := 0.4 + float64(strength)*0.25
	filter := fmt.Sprintf("gblur=sigma=%s:steps=2", formatFloat(sigma))
	return runSimpleImageFilter(ctx, "gaussian-blur-image", filter, "output_format", 0, false)
}

func handleSharpenImage(ctx *core.ExecContext) (map[string]any, error) {
	level, _ := strParam(ctx.Params, "sharpen_level")
	amount := 0.7
	switch level {
	case "medium":
		amount = 1.2
	case "high":
		amount = 2.0
	}
	filter := fmt.Sprintf("unsharp=5:5:%s:5:5:0", formatFloat(amount))
	return runSimpleImageFilter(ctx, "sharpen-image", filter, "output_format", 0, false)
}

func handleCompressImage(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	format := "webp"
	if value, ok := strParam(ctx.Params, "output_format"); ok {
		format = strings.ToLower(value)
	}
	if format == "avif" || format == "heic" {
		return nil, fmt.Errorf("本地模式暂不支持输出 %s，请使用 png/jpeg/webp", format)
	}
	quality, err := intParamDefault(ctx.Params, "quality", 75)
	if err != nil {
		return nil, err
	}
	if quality < 1 || quality > 100 {
		return nil, fmt.Errorf("quality 取值范围为 1 到 100")
	}
	maxSize, hasMaxSize, err := intParam(ctx.Params, "max_size")
	if err != nil {
		return nil, err
	}
	pngLossy, err := boolParam(ctx.Params, "png_lossy", false)
	if err != nil {
		return nil, err
	}
	ext := imageFormatExt(format, inputPath)
	out, err := outputPath(ctx, "compress-image", ext)
	if err != nil {
		return nil, err
	}
	if hasMaxSize && maxSize > 0 && (format == "jpeg" || format == "webp") {
		if err := encodeToMaxSize(inputPath, out, format, quality, maxSize); err != nil {
			return nil, err
		}
		return imageResult(out), nil
	}
	args := []string{"-y", "-hide_banner", "-i", inputPath}
	if format == "png" && pngLossy {
		args = append(args, "-vf", "format=rgb24", "-pred", "mixed")
	}
	args = append(args, imageEncodeArgs(out, quality, true)...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return imageResult(out), nil
}

func encodeToMaxSize(inputPath, out, format string, quality, maxSize int) error {
	q := quality
	for attempt := 0; attempt < 8; attempt++ {
		args := []string{"-y", "-hide_banner", "-i", inputPath}
		args = append(args, imageEncodeArgs(out, q, true)...)
		args = append(args, out)
		if _, err := core.RunFFmpeg(args...); err != nil {
			return err
		}
		stat, err := os.Stat(out)
		if err != nil {
			return err
		}
		if stat.Size() <= int64(maxSize) {
			return nil
		}
		q = q * 3 / 4
		if q < 5 {
			break
		}
	}
	// Last resort: scale down and retry at low quality.
	scale := 0.85
	for attempt := 0; attempt < 5; attempt++ {
		args := []string{"-y", "-hide_banner", "-i", inputPath, "-vf", fmt.Sprintf("scale=iw*%s:-2", formatFloat(scale))}
		args = append(args, imageEncodeArgs(out, 30, true)...)
		args = append(args, out)
		if _, err := core.RunFFmpeg(args...); err != nil {
			return err
		}
		stat, err := os.Stat(out)
		if err == nil && stat.Size() <= int64(maxSize) {
			return nil
		}
		scale *= 0.85
	}
	return nil
}

func handleSlimImage(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	format := "original"
	if value, ok := strParam(ctx.Params, "output_format"); ok {
		format = value
	}
	ext := imageFormatExt(format, inputPath)
	out, err := outputPath(ctx, "slim-image", ext)
	if err != nil {
		return nil, err
	}
	// Best-effort local slim: light denoise + re-encode at optimized quality.
	filter := "hqdn3d=1.5:1.5:3:3,unsharp=3:3:0.4:3:3:0"
	args := []string{"-y", "-hide_banner", "-i", inputPath, "-vf", filter}
	switch imageFormatName(ext) {
	case "jpeg":
		args = append(args, "-frames:v", "1", "-q:v", "3")
	case "webp":
		args = append(args, "-frames:v", "1", "-c:v", "libwebp", "-quality", "78", "-compression_level", "6")
	default:
		args = append(args, "-frames:v", "1", "-compression_level", "9", "-pred", "mixed")
	}
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return imageResult(out), nil
}

func handleEnhanceImage(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	targetW, hasW, _ := intParam(ctx.Params, "target_width")
	targetH, hasH, _ := intParam(ctx.Params, "target_height")
	if !hasW || targetW <= 0 {
		targetW = 0
	}
	if !hasH || targetH <= 0 {
		targetH = 0
	}
	filters := []string{}
	if targetW > 0 || targetH > 0 {
		wExpr := "iw"
		hExpr := "ih"
		if targetW > 0 {
			wExpr = strconv.Itoa(even(targetW))
		}
		if targetH > 0 {
			hExpr = strconv.Itoa(even(targetH))
		}
		if targetW > 0 && targetH == 0 {
			hExpr = "-2"
		}
		if targetH > 0 && targetW == 0 {
			wExpr = "-2"
		}
		if targetW > 0 && targetH > 0 && info.Width > 0 && info.Height > 0 {
			// Keep aspect ratio within the requested box.
			filters = append(filters, fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease:flags=lanczos", even(targetW), even(targetH)))
		} else {
			filters = append(filters, fmt.Sprintf("scale=%s:%s:flags=lanczos", wExpr, hExpr))
		}
	}
	filters = append(filters, "unsharp=5:5:0.8:5:5:0", "eq=contrast=1.04:saturation=1.05")
	return runSimpleImageFilter(ctx, "enhance-image", strings.Join(filters, ","), "output_format", 0, false)
}

func handleCropImage(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	w, h := info.Width, info.Height
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("无法读取图片尺寸")
	}
	mode, _ := strParam(ctx.Params, "crop_mode")
	if mode == "" {
		mode = "directional"
	}
	cropW, hasW, err := intParam(ctx.Params, "crop_width")
	if err != nil {
		return nil, err
	}
	cropH, hasH, err := intParam(ctx.Params, "crop_height")
	if err != nil {
		return nil, err
	}
	var filter string
	switch mode {
	case "circle":
		side := w
		if h < side {
			side = h
		}
		x := (w - side) / 2
		y := (h - side) / 2
		format := "original"
		if value, ok := strParam(ctx.Params, "output_format"); ok {
			format = value
		}
		ext := imageFormatExt(format, inputPath)
		if imageFormatName(ext) == "jpeg" {
			cond := fmt.Sprintf("lte(hypot(X-%d/2,Y-%d/2),%d/2)", side, side, side)
			filter = fmt.Sprintf("crop=%d:%d:%d:%d,geq=r='if(%s,r(X,Y),255)':g='if(%s,g(X,Y),255)':b='if(%s,b(X,Y),255)'", side, side, x, y, cond, cond, cond)
		} else {
			cond := fmt.Sprintf("lte(hypot(X-%d/2,Y-%d/2),%d/2)", side, side, side)
			filter = fmt.Sprintf("format=rgba,crop=%d:%d:%d:%d,geq=r='r(X,Y)':g='g(X,Y)':b='b(X,Y)':a='if(%s,255,0)'", side, side, x, y, cond)
		}
		out, err := outputPath(ctx, "crop-image", ext)
		if err != nil {
			return nil, err
		}
		args := []string{"-y", "-hide_banner", "-i", inputPath, "-vf", filter}
		args = append(args, imageEncodeArgs(out, 0, false)...)
		args = append(args, out)
		if _, err := core.RunFFmpeg(args...); err != nil {
			return nil, err
		}
		return imageResult(out), nil
	case "custom":
		x1, _, _ := intParam(ctx.Params, "custom_x1")
		y1, _, _ := intParam(ctx.Params, "custom_y1")
		x2, _, _ := intParam(ctx.Params, "custom_x2")
		y2, _, _ := intParam(ctx.Params, "custom_y2")
		x1 = clampInt(x1, 0, w)
		y1 = clampInt(y1, 0, h)
		x2 = clampInt(x2, 0, w)
		y2 = clampInt(y2, 0, h)
		if x2 <= x1 || y2 <= y1 {
			return nil, fmt.Errorf("custom 裁剪区域无效：需要 custom_x2 > custom_x1 且 custom_y2 > custom_y1")
		}
		filter = fmt.Sprintf("crop=%d:%d:%d:%d", x2-x1, y2-y1, x1, y1)
	case "origin":
		if (!hasW || cropW <= 0) && (!hasH || cropH <= 0) {
			return nil, fmt.Errorf("origin 模式需要 crop_width 或 crop_height")
		}
		cw, ch := resolveCropSize(w, h, cropW, hasW, cropH, hasH)
		gravity, _ := strParam(ctx.Params, "origin_gravity")
		if gravity == "" {
			gravity = "northwest"
		}
		gx, gy := gravityAnchor(gravity, w, h, cw, ch)
		offX, _, _ := intParam(ctx.Params, "origin_x")
		offY, _, _ := intParam(ctx.Params, "origin_y")
		x := clampInt(gx+offX, 0, w-cw)
		y := clampInt(gy+offY, 0, h-ch)
		filter = fmt.Sprintf("crop=%d:%d:%d:%d", cw, ch, x, y)
	default: // directional
		if (!hasW || cropW <= 0) && (!hasH || cropH <= 0) {
			return nil, fmt.Errorf("directional 模式需要 crop_width 或 crop_height")
		}
		cw, ch := resolveCropSize(w, h, cropW, hasW, cropH, hasH)
		position, _ := strParam(ctx.Params, "crop_position")
		x, y := directionalAnchor(position, w, h, cw, ch)
		filter = fmt.Sprintf("crop=%d:%d:%d:%d", cw, ch, x, y)
	}
	return runSimpleImageFilter(ctx, "crop-image", filter, "output_format", 0, false)
}

func clampInt(value, min, max int) int {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func resolveCropSize(w, h, cropW int, hasW bool, cropH int, hasH bool) (int, int) {
	switch {
	case hasW && cropW > 0 && hasH && cropH > 0:
		return minInt(cropW, w), minInt(cropH, h)
	case hasW && cropW > 0:
		cw := minInt(cropW, w)
		ch := int(math.Round(float64(cw) * float64(h) / float64(w)))
		if ch > h {
			ch = h
		}
		return cw, maxInt(ch, 1)
	default:
		ch := minInt(cropH, h)
		cw := int(math.Round(float64(ch) * float64(w) / float64(h)))
		if cw > w {
			cw = w
		}
		return maxInt(cw, 1), ch
	}
}

func directionalAnchor(position string, w, h, cw, ch int) (int, int) {
	switch position {
	case "up":
		return (w - cw) / 2, 0
	case "down":
		return (w - cw) / 2, h - ch
	case "left":
		return 0, (h - ch) / 2
	case "right":
		return w - cw, (h - ch) / 2
	default:
		return (w - cw) / 2, (h - ch) / 2
	}
}

func gravityAnchor(gravity string, w, h, cw, ch int) (int, int) {
	var x, y int
	switch gravity {
	case "north":
		x, y = (w-cw)/2, 0
	case "northeast":
		x, y = w-cw, 0
	case "west":
		x, y = 0, (h-ch)/2
	case "center":
		x, y = (w-cw)/2, (h-ch)/2
	case "east":
		x, y = w-cw, (h-ch)/2
	case "southwest":
		x, y = 0, h-ch
	case "south":
		x, y = (w-cw)/2, h-ch
	case "southeast":
		x, y = w-cw, h-ch
	default:
		x, y = 0, 0
	}
	return x, y
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func handleResizeImage(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	longSide, _, err := intParam(ctx.Params, "resize_long")
	if err != nil {
		return nil, err
	}
	shortSide, _, err := intParam(ctx.Params, "resize_short")
	if err != nil {
		return nil, err
	}
	if longSide <= 0 && shortSide <= 0 {
		return nil, fmt.Errorf("resize_long 与 resize_short 至少提供一个大于 0 的值")
	}
	mode, _ := strParam(ctx.Params, "resize_mode")
	if mode == "" {
		mode = "contain"
	}
	adaptive, _, _ := stringSliceParam(ctx.Params, "resize_adaptive")
	allowEnlarge, allowShrink := true, true
	if len(adaptive) > 0 {
		allowEnlarge, allowShrink = false, false
		for _, item := range adaptive {
			switch item {
			case "enlarge":
				allowEnlarge = true
			case "shrink":
				allowShrink = true
			}
		}
	}
	w, h := info.Width, info.Height
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("无法读取图片尺寸")
	}
	targetW, targetH := w, h
	if longSide > 0 && shortSide <= 0 {
		if w >= h {
			targetW = longSide
			targetH = int(math.Round(float64(longSide) * float64(h) / float64(w)))
		} else {
			targetH = longSide
			targetW = int(math.Round(float64(longSide) * float64(w) / float64(h)))
		}
	} else if shortSide > 0 && longSide <= 0 {
		if w <= h {
			targetW = shortSide
			targetH = int(math.Round(float64(shortSide) * float64(h) / float64(w)))
		} else {
			targetH = shortSide
			targetW = int(math.Round(float64(shortSide) * float64(w) / float64(h)))
		}
	} else {
		boxW, boxH := longSide, shortSide
		switch mode {
		case "exact":
			targetW, targetH = boxW, boxH
		case "cover":
			ratioW := float64(boxW) / float64(w)
			ratioH := float64(boxH) / float64(h)
			scale := math.Max(ratioW, ratioH)
			targetW = int(math.Round(float64(w) * scale))
			targetH = int(math.Round(float64(h) * scale))
		default: // contain
			ratioW := float64(boxW) / float64(w)
			ratioH := float64(boxH) / float64(h)
			scale := math.Min(ratioW, ratioH)
			targetW = int(math.Round(float64(w) * scale))
			targetH = int(math.Round(float64(h) * scale))
		}
	}
	if targetW < 1 {
		targetW = 1
	}
	if targetH < 1 {
		targetH = 1
	}
	enlarging := targetW > w || targetH > h
	shrinking := targetW < w || targetH < h
	if (enlarging && !allowEnlarge) || (shrinking && !allowShrink) {
		targetW, targetH = w, h
	}
	filter := fmt.Sprintf("scale=%d:%d:flags=lanczos", targetW, targetH)
	if longSide > 0 && shortSide > 0 && mode == "cover" {
		filter = fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=increase:flags=lanczos,crop=%d:%d", targetW, targetH, targetW, targetH)
	}
	return runSimpleImageFilter(ctx, "resize-image", filter, "output_format", 0, false)
}

func handleRotateImage(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	angle, ok, err := intParam(ctx.Params, "rotate_angle")
	if err != nil || !ok {
		return nil, fmt.Errorf("rotate_angle 是必填参数")
	}
	if angle <= 0 || angle >= 360 {
		return nil, fmt.Errorf("rotate_angle 必须大于 0 且小于 360")
	}
	fill, _ := strParam(ctx.Params, "fill_color")
	if fill == "" {
		fill = "Black"
	}
	format := "webp"
	if value, ok := strParam(ctx.Params, "output_format"); ok {
		format = value
	}
	ext := imageFormatExt(format, inputPath)
	out, err := outputPath(ctx, "rotate-image", ext)
	if err != nil {
		return nil, err
	}
	// Cloud spec: rotate_angle is counter-clockwise; ffmpeg rotate uses clockwise direction.
	rad := fmt.Sprintf("-%s*PI/180", strconv.Itoa(angle))
	var filter string
	switch fill {
	case "White":
		filter = fmt.Sprintf("rotate=%s:ow=rotw(%s):oh=roth(%s):fillcolor=white", rad, rad, rad)
	case "Transparent":
		filter = fmt.Sprintf("format=rgba,rotate=%s:ow=rotw(%s):oh=roth(%s):fillcolor=black@0", rad, rad, rad)
	default:
		filter = fmt.Sprintf("rotate=%s:ow=rotw(%s):oh=roth(%s):fillcolor=black", rad, rad, rad)
	}
	args := []string{"-y", "-hide_banner", "-i", inputPath, "-vf", filter}
	args = append(args, imageEncodeArgs(out, 0, false)...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return imageResult(out), nil
}

func handleRoundCornerImage(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	w, h := info.Width, info.Height
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("无法读取图片尺寸")
	}
	cornerType, _ := strParam(ctx.Params, "corner_type")
	if cornerType == "" {
		cornerType = "circle"
	}
	rx, ry := 50, 50
	if cornerType == "ellipse" {
		rx, _ = intParamDefault(ctx.Params, "ellipse_radius_x", 40)
		ry, _ = intParamDefault(ctx.Params, "ellipse_radius_y", 60)
	} else {
		r, _ := intParamDefault(ctx.Params, "circle_radius", 50)
		rx, ry = r, r
	}
	if rx < 0 {
		rx = 0
	}
	if ry < 0 {
		ry = 0
	}
	rx = minInt(rx, w/2)
	ry = minInt(ry, h/2)
	format := "webp"
	if value, ok := strParam(ctx.Params, "output_format"); ok {
		format = value
	}
	ext := imageFormatExt(format, inputPath)
	out, err := outputPath(ctx, "round-corner-image", ext)
	if err != nil {
		return nil, err
	}
	var filter string
	if rx == 0 || ry == 0 {
		filter = "null"
	} else {
		dx := fmt.Sprintf("max(0,max(%d-X,X-%d))", rx, w-1-rx)
		dy := fmt.Sprintf("max(0,max(%d-Y,Y-%d))", ry, h-1-ry)
		cond := fmt.Sprintf("lte(pow(%s/%d,2)+pow(%s/%d,2),1)", dx, rx, dy, ry)
		if imageFormatName(ext) == "jpeg" {
			filter = fmt.Sprintf("geq=r='if(%s,r(X,Y),255)':g='if(%s,g(X,Y),255)':b='if(%s,b(X,Y),255)'", cond, cond, cond)
		} else {
			filter = fmt.Sprintf("format=rgba,geq=r='r(X,Y)':g='g(X,Y)':b='b(X,Y)':a='if(%s,255,0)'", cond)
		}
	}
	args := []string{"-y", "-hide_banner", "-i", inputPath, "-vf", filter}
	args = append(args, imageEncodeArgs(out, 0, false)...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return imageResult(out), nil
}

func handleMosaicImage(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	mosaicType, _ := strParam(ctx.Params, "mosaic_type")
	if mosaicType == "" {
		mosaicType = "full-image"
	}
	stepX, _ := intParamDefault(ctx.Params, "mosaic_step_x", 12)
	stepY, _ := intParamDefault(ctx.Params, "mosaic_step_y", 12)
	if stepX < 1 {
		stepX = 1
	}
	if stepY < 1 {
		stepY = 1
	}
	format := "original"
	if value, ok := strParam(ctx.Params, "output_format"); ok {
		format = value
	}
	ext := imageFormatExt(format, inputPath)
	out, err := outputPath(ctx, "mosaic-image", ext)
	if err != nil {
		return nil, err
	}
	if mosaicType == "specify-region" {
		regions, ok, err := objectSliceParam(ctx.Params, "mosaic_regions")
		if err != nil {
			return nil, err
		}
		if !ok || len(regions) == 0 {
			return nil, fmt.Errorf("specify-region 模式需要 mosaic_regions")
		}
		regionsValid := make([]map[string]any, 0, len(regions))
		for _, region := range regions {
			if len(regionsValid) >= 3 {
				break
			}
			x1, _, _ := intParam(region, "top_left_x")
			y1, _, _ := intParam(region, "top_left_y")
			x2, _, _ := intParam(region, "bottom_right_x")
			y2, _, _ := intParam(region, "bottom_right_y")
			if x2 <= x1 || y2 <= y1 {
				continue
			}
			regionsValid = append(regionsValid, region)
		}
		splits := len(regionsValid)
		if splits == 0 {
			return nil, fmt.Errorf("mosaic_regions 中没有有效区域")
		}
		var complex strings.Builder
		// Split the base video into one untouched copy plus one copy per region.
		splitLabels := "[base]"
		for i := 0; i < splits; i++ {
			splitLabels += fmt.Sprintf("[r%d]", i)
		}
		complex.WriteString(fmt.Sprintf("[0:v]split=%d%s", splits+1, splitLabels))
		for i, region := range regionsValid {
			x1, _, _ := intParam(region, "top_left_x")
			y1, _, _ := intParam(region, "top_left_y")
			x2, _, _ := intParam(region, "bottom_right_x")
			y2, _, _ := intParam(region, "bottom_right_y")
			complex.WriteString(fmt.Sprintf(";[r%d]crop=%d:%d:%d:%d,pixelize=width=%d:height=%d[p%d]", i, x2-x1, y2-y1, x1, y1, stepX, stepY, i))
		}
		current := "[base]"
		for i, region := range regionsValid {
			x1, _, _ := intParam(region, "top_left_x")
			y1, _, _ := intParam(region, "top_left_y")
			next := fmt.Sprintf("[b%d]", i)
			if i == splits-1 {
				next = "[outv]"
			}
			complex.WriteString(fmt.Sprintf(";%s[p%d]overlay=%d:%d%s", current, i, x1, y1, next))
			current = next
		}
		args := []string{"-y", "-hide_banner", "-i", inputPath, "-filter_complex", complex.String(), "-map", "[outv]"}
		args = append(args, imageEncodeArgs(out, 0, false)...)
		args = append(args, out)
		if _, err := core.RunFFmpeg(args...); err != nil {
			return nil, err
		}
		return imageResult(out), nil
	}
	filter := fmt.Sprintf("pixelize=width=%d:height=%d", stepX, stepY)
	args := []string{"-y", "-hide_banner", "-i", inputPath, "-vf", filter}
	args = append(args, imageEncodeArgs(out, 0, false)...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return imageResult(out), nil
}

func handleAddImageWatermark(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	watermarkType, _ := strParam(ctx.Params, "watermark_type")
	if watermarkType == "" {
		watermarkType = "text"
	}
	position, _ := strParam(ctx.Params, "watermark_position")
	if position == "" {
		position = "bottom_right"
	}
	offsetX, _ := intParamDefault(ctx.Params, "watermark_position_offset_x", 0)
	offsetY, _ := intParamDefault(ctx.Params, "watermark_position_offset_y", 0)
	tile, err := boolParam(ctx.Params, "enable_tile", false)
	if err != nil {
		return nil, err
	}
	format := "original"
	if value, ok := strParam(ctx.Params, "output_format"); ok {
		format = value
	}
	ext := imageFormatExt(format, inputPath)
	out, err := outputPath(ctx, "add-image-watermark", ext)
	if err != nil {
		return nil, err
	}

	if watermarkType == "image" {
		watermarkURL, err := reqStr(ctx.Params, "watermark_image_url")
		if err != nil {
			return nil, fmt.Errorf("图片水印需要 watermark_image_url")
		}
		wmPath, err := materializeValue(ctx, watermarkURL)
		if err != nil {
			return nil, err
		}
		opacity, _ := intParamDefault(ctx.Params, "watermark_image_opacity", 100)
		if opacity < 0 {
			opacity = 0
		}
		if opacity > 100 {
			opacity = 100
		}
		alpha := formatFloat(float64(opacity) / 100.0)
		xExpr, yExpr := watermarkPosExpr(position, offsetX, offsetY)
		if tile {
			var complex strings.Builder
			complex.WriteString("[0:v]null[canvas];")
			cols := maxInt(info.Width/120, 1)
			rows := maxInt(info.Height/120, 1)
			if cols*rows > 25 {
				scale := math.Sqrt(25 / float64(cols*rows))
				cols = maxInt(int(float64(cols)*scale), 1)
				rows = maxInt(int(float64(rows)*scale), 1)
			}
			for r := 0; r < rows; r++ {
				for c := 0; c < cols; c++ {
					idx := r*cols + c
					complex.WriteString(fmt.Sprintf("[1:v]format=rgba,colorchannelmixer=aa=%s[w%d];", alpha, idx))
					next := fmt.Sprintf("[t%d]", idx)
					if idx == rows*cols-1 {
						next = "[outv]"
					}
					prev := "[canvas]"
					if idx > 0 {
						prev = fmt.Sprintf("[t%d]", idx-1)
					}
					complex.WriteString(fmt.Sprintf("%s[w%d]overlay=%d:%d%s", prev, idx, c*info.Width/cols, r*info.Height/rows, next))
					if idx < rows*cols-1 {
						complex.WriteString(";")
					}
				}
			}
			args := []string{"-y", "-hide_banner", "-i", inputPath, "-i", wmPath, "-filter_complex", complex.String(), "-map", "[outv]"}
			args = append(args, imageEncodeArgs(out, 0, false)...)
			args = append(args, out)
			if _, err := core.RunFFmpeg(args...); err != nil {
				return nil, err
			}
			return imageResult(out), nil
		}
		complex := fmt.Sprintf("[1:v]format=rgba,colorchannelmixer=aa=%s[wm];[0:v][wm]overlay=%s:%s[outv]", alpha, xExpr, yExpr)
		args := []string{"-y", "-hide_banner", "-i", inputPath, "-i", wmPath, "-filter_complex", complex, "-map", "[outv]"}
		args = append(args, imageEncodeArgs(out, 0, false)...)
		args = append(args, out)
		if _, err := core.RunFFmpeg(args...); err != nil {
			return nil, err
		}
		return imageResult(out), nil
	}

	text, ok := strParam(ctx.Params, "watermark_text")
	if !ok {
		return nil, fmt.Errorf("文字水印需要 watermark_text")
	}
	color := "#FFFFFF"
	if value, ok := strParam(ctx.Params, "watermark_text_color"); ok {
		color = value
	}
	color = strings.TrimPrefix(color, "#")
	if len(color) != 6 {
		color = "FFFFFF"
	}
	fontSize, _ := intParamDefault(ctx.Params, "watermark_text_font_size", 30)
	if fontSize < 1 {
		fontSize = 1
	}
	opacity, _ := intParamDefault(ctx.Params, "watermark_text_opacity", 30)
	if opacity < 0 {
		opacity = 0
	}
	if opacity > 100 {
		opacity = 100
	}
	alpha := formatFloat(float64(opacity) / 100.0)
	textFile, err := writeTempText(ctx, "watermark", strings.ReplaceAll(text, "\\n", "\n"))
	if err != nil {
		return nil, err
	}
	fontColor := fmt.Sprintf("0x%s@%s", color, alpha)
	fontOpt := ""
	if font := findFontFile(); font != "" {
		fontOpt = fmt.Sprintf(":fontfile='%s'", filterPath(font))
	}
	textOpt := fmt.Sprintf("drawtext=textfile='%s'%s:fontsize=%d:fontcolor=%s", filterPath(textFile), fontOpt, fontSize, fontColor)
	if tile {
		// Tile text across the image with a simple grid.
		colStep := maxInt(fontSize*6, 80)
		rowStep := maxInt(fontSize*4, 60)
		cols := maxInt(info.Width/colStep, 1)
		rows := maxInt(info.Height/rowStep, 1)
		filters := []string{}
		count := 0
		for r := 0; r < rows && count < 24; r++ {
			for c := 0; c < cols && count < 24; c++ {
				filters = append(filters, fmt.Sprintf("%s:x=%d:y=%d", textOpt, c*colStep, r*rowStep))
				count++
			}
		}
		if len(filters) == 0 {
			filters = append(filters, textOpt)
		}
		return runSimpleImageFilterWithInput(ctx, inputPath, "add-image-watermark", strings.Join(filters, ","), ext, out)
	}
	xExpr, yExpr := watermarkTextPosExpr(position, offsetX, offsetY)
	filter := fmt.Sprintf("%s:x=%s:y=%s", textOpt, xExpr, yExpr)
	return runSimpleImageFilterWithInput(ctx, inputPath, "add-image-watermark", filter, ext, out)
}

func runSimpleImageFilterWithInput(ctx *core.ExecContext, inputPath, command, filter, ext, out string) (map[string]any, error) {
	_ = ctx
	_ = command
	_ = ext
	args := []string{"-y", "-hide_banner", "-i", inputPath, "-vf", filter}
	args = append(args, imageEncodeArgs(out, 0, false)...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return imageResult(out), nil
}

func watermarkPosExpr(position string, ox, oy int) (string, string) {
	switch position {
	case "top_left":
		return fmt.Sprintf("%d", ox), fmt.Sprintf("%d", oy)
	case "top_center":
		return fmt.Sprintf("(W-w)/2+%d", ox), fmt.Sprintf("%d", oy)
	case "top_right":
		return fmt.Sprintf("W-w-%d", ox), fmt.Sprintf("%d", oy)
	case "left_center":
		return fmt.Sprintf("%d", ox), fmt.Sprintf("(H-h)/2+%d", oy)
	case "center":
		return "(W-w)/2", "(H-h)/2"
	case "right_center":
		return fmt.Sprintf("W-w-%d", ox), fmt.Sprintf("(H-h)/2+%d", oy)
	case "bottom_left":
		return fmt.Sprintf("%d", ox), fmt.Sprintf("H-h-%d", oy)
	case "bottom_center":
		return fmt.Sprintf("(W-w)/2+%d", ox), fmt.Sprintf("H-h-%d", oy)
	default: // bottom_right
		return fmt.Sprintf("W-w-%d", ox), fmt.Sprintf("H-h-%d", oy)
	}
}

func watermarkTextPosExpr(position string, ox, oy int) (string, string) {
	switch position {
	case "top_left":
		return fmt.Sprintf("%d", ox), fmt.Sprintf("%d", oy)
	case "top_center":
		return fmt.Sprintf("(w-w)/2+%d", ox), fmt.Sprintf("%d", oy)
	case "top_right":
		return fmt.Sprintf("W-tw-%d", ox), fmt.Sprintf("%d", oy)
	case "left_center":
		return fmt.Sprintf("%d", ox), fmt.Sprintf("(H-th)/2+%d", oy)
	case "center":
		return "(W-tw)/2", "(H-th)/2"
	case "right_center":
		return fmt.Sprintf("W-tw-%d", ox), fmt.Sprintf("(H-th)/2+%d", oy)
	case "bottom_left":
		return fmt.Sprintf("%d", ox), fmt.Sprintf("H-th-%d", oy)
	case "bottom_center":
		return fmt.Sprintf("(W-tw)/2+%d", ox), fmt.Sprintf("H-th-%d", oy)
	default:
		return fmt.Sprintf("W-tw-%d", ox), fmt.Sprintf("H-th-%d", oy)
	}
}

func handleProbeImageMetadata(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	infoType, _ := strParam(ctx.Params, "info_type")
	if infoType == "" {
		infoType = "metadata"
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(inputPath)), ".")
	formatName := ext
	if info.Codec != "" {
		switch info.Codec {
		case "mjpeg":
			formatName = "jpeg"
		case "png", "webp", "gif", "bmp", "tiff":
			formatName = info.Codec
		}
	}
	switch infoType {
	case "avghue":
		color, err := averageHueColor(inputPath)
		if err != nil {
			return nil, err
		}
		return map[string]any{"color": color}, nil
	case "alpha":
		hasAlpha := pixFmtHasAlpha(info.PixFmt)
		ratio, err := alphaRatio(inputPath)
		if err != nil {
			return nil, err
		}
		result := map[string]any{
			"format":       formatName,
			"width":        info.Width,
			"height":       info.Height,
			"has_alpha":    hasAlpha,
			"alpha_ratio":  ratio,
			"is_animation": false,
		}
		return result, nil
	case "blurhash":
		hash, err := computeBlurhash(inputPath)
		if err != nil {
			return nil, err
		}
		return map[string]any{"blurhash": hash}, nil
	default:
		md5Value, _ := fileMD5Sum(inputPath)
		frameCount := 1
		isAnim := false
		if frames, err := ffprobeFrameCount(inputPath); err == nil && frames > 0 {
			frameCount = frames
			isAnim = frames > 1
		}
		result := map[string]any{
			"format":       formatName,
			"width":        info.Width,
			"height":       info.Height,
			"size":         info.Size,
			"md5":          md5Value,
			"color_model":  info.PixFmt,
			"frame_count":  frameCount,
			"duration":     info.Duration,
			"is_animation": isAnim,
			"has_alpha":    pixFmtHasAlpha(info.PixFmt),
		}
		return result, nil
	}
}

func pixFmtHasAlpha(pixFmt string) bool {
	lower := strings.ToLower(pixFmt)
	if lower == "" {
		return false
	}
	for _, marker := range []string{"rgba", "bgra", "argb", "abgr", "yuva", "gbrap", "ya8", "ya16", "pal8", "rgba64", "bgra64"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func fileMD5Sum(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:]), nil
}

func ffprobeFrameCount(path string) (int, error) {
	raw, err := core.RunFFprobe("-v", "error", "-select_streams", "v:0", "-show_entries", "stream=nb_frames", "-of", "csv=p=0", path)
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(string(raw))
	text = strings.TrimRight(text, ",")
	if text == "" || strings.EqualFold(text, "N/A") {
		return 0, nil
	}
	return strconv.Atoi(text)
}

func averageHueColor(path string) (string, error) {
	raw, err := core.RunFFmpegOutput("-v", "error", "-i", path, "-vf", "scale=1:1:flags=area,format=rgb24", "-f", "rawvideo", "-")
	if err != nil {
		return "", err
	}
	if len(raw) < 3 {
		return "", fmt.Errorf("无法读取图像主题色")
	}
	return fmt.Sprintf("#%02X%02X%02X", raw[0], raw[1], raw[2]), nil
}

func alphaRatio(path string) (float64, error) {
	raw, err := core.RunFFmpegOutput("-v", "error", "-i", path, "-vf", "scale=32:32:flags=area,format=rgba", "-f", "rawvideo", "-")
	if err != nil {
		return 0, err
	}
	if len(raw) < 4 {
		return 0, nil
	}
	total := len(raw) / 4
	transparent := 0
	for i := 0; i < total; i++ {
		alpha := raw[i*4+3]
		if alpha < 250 {
			transparent++
		}
	}
	return float64(transparent) / float64(total), nil
}

// computeBlurhash implements the standard BlurHash algorithm (4x3 components).
func computeBlurhash(path string) (string, error) {
	const size = 32
	const compX = 4
	const compY = 3
	raw, err := core.RunFFmpegOutput("-v", "error", "-i", path, "-vf", fmt.Sprintf("scale=%d:%d:flags=area,format=rgb24", size, size), "-f", "rawvideo", "-")
	if err != nil {
		return "", err
	}
	if len(raw) < size*size*3 {
		return "", fmt.Errorf("无法读取图像像素")
	}
	linear := make([]float64, size*size*3)
	for i := 0; i < size*size; i++ {
		for c := 0; c < 3; c++ {
			linear[i*3+c] = sRGBToLinear(float64(raw[i*3+c]) / 255.0)
		}
	}
	dc := make([]float64, compX*compY*3)
	for cy := 0; cy < compY; cy++ {
		for cx := 0; cx < compX; cx++ {
			normal := 1.0
			if cx != 0 || cy != 0 {
				normal = 2.0
			}
			for c := 0; c < 3; c++ {
				var sum float64
				for x := 0; x < size; x++ {
					for y := 0; y < size; y++ {
						basis := math.Cos(math.Pi*float64(cx)*float64(x)/float64(size)) * math.Cos(math.Pi*float64(cy)*float64(y)/float64(size))
						sum += basis * linear[(y*size+x)*3+c]
					}
				}
				dc[(cy*compX+cx)*3+c] = sum * normal / float64(size*size)
			}
		}
	}
	const base83 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz#$%*+,-.:;=?@[]^_{|}~"
	encode83 := func(value int, length int) string {
		out := make([]byte, length)
		for i := length - 1; i >= 0; i-- {
			out[i] = base83[value%83]
			value /= 83
		}
		return string(out)
	}
	var out strings.Builder
	sizeFlag := (compX - 1) + (compY-1)*9
	out.WriteString(encode83(sizeFlag, 1))

	maxAC := 0.0
	for cy := 0; cy < compY; cy++ {
		for cx := 0; cx < compX; cx++ {
			if cx == 0 && cy == 0 {
				continue
			}
			for c := 0; c < 3; c++ {
				if v := math.Abs(dc[(cy*compX+cx)*3+c]); v > maxAC {
					maxAC = v
				}
			}
		}
	}
	quantMax := int(math.Floor(maxAC*166 - 0.5))
	if quantMax < 0 {
		quantMax = 0
	}
	if quantMax > 82 {
		quantMax = 82
	}
	out.WriteString(encode83(quantMax, 1))
	actualMax := float64(quantMax+1) / 166.0

	toSRGB := func(value float64) int {
		if value <= 0 {
			return 0
		}
		if value >= 1 {
			return 255
		}
		if value <= 0.0031308 {
			value = value * 12.92
		} else {
			value = 1.055*math.Pow(value, 1/2.4) - 0.055
		}
		return int(math.Round(value * 255))
	}
	dcValue := toSRGB(dc[0])*256*256 + toSRGB(dc[1])*256 + toSRGB(dc[2])
	out.WriteString(encode83(dcValue, 4))
	quantAC := func(value float64) int {
		if actualMax <= 0 {
			return 9
		}
		sign := 1.0
		if value < 0 {
			sign = -1
		}
		q := int(math.Floor(sign*math.Abs(value)/actualMax*9 + 0.5))
		if q < -9 {
			q = -9
		}
		if q > 9 {
			q = 9
		}
		return q + 9
	}
	for cy := 0; cy < compY; cy++ {
		for cx := 0; cx < compX; cx++ {
			if cx == 0 && cy == 0 {
				continue
			}
			r := quantAC(dc[(cy*compX+cx)*3])
			g := quantAC(dc[(cy*compX+cx)*3+1])
			b := quantAC(dc[(cy*compX+cx)*3+2])
			out.WriteString(encode83(r*19*19+g*19+b, 2))
		}
	}
	return out.String(), nil
}

func sRGBToLinear(value float64) float64 {
	if value <= 0.04045 {
		return value / 12.92
	}
	return math.Pow((value+0.055)/1.055, 2.4)
}

var _ = base64.StdEncoding
var _ = json.Marshal
