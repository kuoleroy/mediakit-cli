//go:build !mediakit_cloud_only

package manual

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"mediakit-cli/internal/local/core"
)

// ---------------------------------------------------------------------------
// WorkBuddy model access (DeepSeek etc. configured in ~/.workbuddy/models.json)
// ---------------------------------------------------------------------------

type wbModel struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	URL            string `json:"url"`
	APIKey         string `json:"apiKey"`
	SupportsImages bool   `json:"supportsImages"`
}

func loadWorkBuddyModel(requireVision bool) (wbModel, error) {
	candidates := []string{}
	if custom := strings.TrimSpace(os.Getenv("WORKBUDDY_MODELS_FILE")); custom != "" {
		candidates = append(candidates, custom)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".workbuddy", "models.json"))
	}
	if profile := strings.TrimSpace(os.Getenv("USERPROFILE")); profile != "" {
		candidates = append(candidates, filepath.Join(profile, ".workbuddy", "models.json"))
	}
	var raw []byte
	var readErr error
	for _, path := range candidates {
		data, err := os.ReadFile(path)
		if err == nil && len(bytes.TrimSpace(data)) > 0 {
			raw = data
			readErr = nil
			break
		}
		if err != nil {
			readErr = err
		}
	}
	if raw == nil {
		return wbModel{}, fmt.Errorf("未找到 WorkBuddy 模型配置(~/.workbuddy/models.json): %v", readErr)
	}
	var models []wbModel
	if err := json.Unmarshal(raw, &models); err != nil {
		var wrapper struct {
			Models []wbModel `json:"models"`
		}
		if err2 := json.Unmarshal(raw, &wrapper); err2 != nil || len(wrapper.Models) == 0 {
			return wbModel{}, fmt.Errorf("解析 ~/.workbuddy/models.json 失败: %v", err)
		}
		models = wrapper.Models
	}
	if len(models) == 0 {
		return wbModel{}, fmt.Errorf("~/.workbuddy/models.json 中没有可用模型")
	}
	wantID := strings.TrimSpace(os.Getenv("WORKBUDDY_MODEL_ID"))
	pick := -1
	for i, m := range models {
		if strings.TrimSpace(m.URL) == "" || strings.TrimSpace(m.APIKey) == "" {
			continue
		}
		if requireVision && !m.SupportsImages {
			continue
		}
		if wantID != "" && m.ID != wantID && m.Name != wantID {
			continue
		}
		pick = i
		if requireVision == m.SupportsImages {
			break
		}
	}
	if pick < 0 {
		// Fall back to the first usable model even if vision flag is not set.
		for i, m := range models {
			if strings.TrimSpace(m.URL) != "" && strings.TrimSpace(m.APIKey) != "" {
				pick = i
				break
			}
		}
	}
	if pick < 0 {
		return wbModel{}, fmt.Errorf("~/.workbuddy/models.json 中没有带 apiKey/url 的可用模型")
	}
	return models[pick], nil
}

func chatCompletion(model wbModel, messages []map[string]any, maxTokens int, temperature float64) (string, map[string]any, error) {
	if maxTokens <= 0 {
		maxTokens = 1024
	}
	body := map[string]any{
		"model":       model.ID,
		"messages":    messages,
		"max_tokens":  maxTokens,
		"temperature": temperature,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", nil, err
	}
	req, err := http.NewRequest(http.MethodPost, model.URL, bytes.NewReader(raw))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+model.APIKey)
	client := &http.Client{Timeout: 240 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("调用 WorkBuddy 模型失败: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := string(respBody)
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return "", nil, fmt.Errorf("WorkBuddy 模型返回 HTTP %d: %s", resp.StatusCode, msg)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", nil, fmt.Errorf("解析模型响应失败: %v", err)
	}
	if len(parsed.Choices) == 0 {
		return "", parsed.Usage, fmt.Errorf("模型未返回任何内容")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), parsed.Usage, nil
}

func visionMessage(prompt string, imageDataURLs []string) map[string]any {
	content := []any{map[string]any{"type": "text", "text": prompt}}
	for _, url := range imageDataURLs {
		content = append(content, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": url},
		})
	}
	return map[string]any{"role": "user", "content": content}
}

func stripJSONFence(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```") {
		if idx := strings.Index(text, "\n"); idx >= 0 {
			text = text[idx+1:]
		}
		if end := strings.LastIndex(text, "```"); end >= 0 {
			text = text[:end]
		}
	}
	text = strings.TrimSpace(text)
	startObj := strings.Index(text, "{")
	startArr := strings.Index(text, "[")
	start := -1
	switch {
	case startObj >= 0 && startArr >= 0:
		if startObj < startArr {
			start = startObj
		} else {
			start = startArr
		}
	case startObj >= 0:
		start = startObj
	case startArr >= 0:
		start = startArr
	}
	if start < 0 {
		return text
	}
	end := strings.LastIndexAny(text, "}]")
	if end < start {
		return text[start:]
	}
	return text[start : end+1]
}

func parseModelJSON(text string, out any) error {
	cleaned := stripJSONFence(text)
	if err := json.Unmarshal([]byte(cleaned), out); err != nil {
		return fmt.Errorf("模型响应不是合法 JSON: %v (原始内容: %.200s)", err, cleaned)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Media helpers
// ---------------------------------------------------------------------------

func imageAsDataURL(path string, maxEdge int, tempDir string) (string, error) {
	target := path
	if maxEdge > 0 {
		info, err := probeMedia(path)
		if err != nil {
			return "", err
		}
		if info.Width > maxEdge || info.Height > maxEdge || !isSmallImageExt(path) {
			resized := filepath.Join(tempDir, fmt.Sprintf("vision-%d.jpg", time.Now().UnixNano()))
			longSide := info.Width
			if info.Height > longSide {
				longSide = info.Height
			}
			filter := fmt.Sprintf("scale='if(gte(iw,ih),min(%d,iw),-2)':'if(gte(iw,ih),-2,min(%d,ih))':flags=lanczos", maxEdge, maxEdge)
			if longSide <= maxEdge && isSmallImageExt(path) {
				filter = "null"
			}
			args := []string{"-y", "-hide_banner", "-loglevel", "error", "-i", path, "-frames:v", "1"}
			if filter != "null" {
				args = append(args, "-vf", filter)
			}
			args = append(args, "-q:v", "3", resized)
			if _, err := core.RunFFmpeg(args...); err != nil {
				return "", err
			}
			target = resized
		}
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return "", err
	}
	mime := "image/jpeg"
	switch strings.ToLower(filepath.Ext(target)) {
	case ".png":
		mime = "image/png"
	case ".webp":
		mime = "image/webp"
	case ".gif":
		mime = "image/gif"
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

func isSmallImageExt(path string) bool {
	stat, err := os.Stat(path)
	if err != nil || stat.Size() > 1_500_000 {
		return false
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return true
	}
	return false
}

func extractFrameAt(inputPath string, t float64, width int, tempDir string) (string, error) {
	if width <= 0 {
		width = 480
	}
	out := filepath.Join(tempDir, fmt.Sprintf("frame-%d.jpg", time.Now().UnixNano()))
	args := []string{"-y", "-hide_banner", "-loglevel", "error", "-ss", formatFloat(t), "-i", inputPath, "-frames:v", "1", "-vf", fmt.Sprintf("scale=%d:-2:flags=lanczos", width), "-q:v", "4", out}
	if _, err := core.RunFFmpeg(args...); err != nil {
		return "", err
	}
	return out, nil
}

type sampledFrame struct {
	Time float64
	Path string
}

func sampleVideoFrames(inputPath string, duration float64, maxFrames int, width int, tempDir string) ([]sampledFrame, error) {
	if maxFrames < 1 {
		maxFrames = 1
	}
	if duration <= 0 {
		return nil, fmt.Errorf("无法读取视频时长")
	}
	frames := []sampledFrame{}
	for i := 0; i < maxFrames; i++ {
		var t float64
		if maxFrames == 1 {
			t = duration / 2
		} else {
			t = duration * float64(i) / float64(maxFrames-1)
		}
		if t >= duration {
			t = math.Max(duration-0.05, 0)
		}
		path, err := extractFrameAt(inputPath, t, width, tempDir)
		if err != nil {
			continue
		}
		frames = append(frames, sampledFrame{Time: round3(t), Path: path})
	}
	if len(frames) == 0 {
		return nil, fmt.Errorf("无法从视频中抽帧")
	}
	return frames, nil
}

func frameDataURLs(frames []sampledFrame, tempDir string) ([]string, error) {
	urls := make([]string, 0, len(frames))
	for _, frame := range frames {
		url, err := imageAsDataURL(frame.Path, 0, tempDir)
		if err != nil {
			return nil, err
		}
		urls = append(urls, url)
	}
	return urls, nil
}

// ---------------------------------------------------------------------------
// image-ocr
// ---------------------------------------------------------------------------

func handleImageOCR(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	info, _ := probeMedia(inputPath)
	model, err := loadWorkBuddyModel(true)
	if err != nil {
		return nil, err
	}
	dataURL, err := imageAsDataURL(inputPath, 1600, ctx.TempDir)
	if err != nil {
		return nil, err
	}
	prompt := "你是一个OCR引擎。请识别图片中出现的所有印刷体或手写文字，按从上到下、从左到右的顺序输出。" +
		"只返回一个JSON对象，格式为：{\"blocks\":[{\"content\":\"识别出的文字\",\"confidence\":0.95,\"bbox\":[x1,y1,x2,y2]}]}。" +
		"bbox为文字框在图片中的归一化坐标，取值范围0到1，分别表示左上角x、左上角y、右下角x、右下角y。无法识别时返回 {\"blocks\":[]}。"
	content, _, err := chatCompletion(model, []map[string]any{visionMessage(prompt, []string{dataURL})}, 2048, 0.1)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Blocks []struct {
			Content    string    `json:"content"`
			Confidence float64   `json:"confidence"`
			BBox       []float64 `json:"bbox"`
		} `json:"blocks"`
	}
	results := []any{}
	if err := parseModelJSON(content, &parsed); err == nil {
		for _, block := range parsed.Blocks {
			text := strings.TrimSpace(block.Content)
			if text == "" {
				continue
			}
			conf := block.Confidence
			if conf <= 0 {
				conf = 0.9
			}
			if conf > 1 {
				conf = conf / 100
			}
			w, h := float64(info.Width), float64(info.Height)
			x1, y1, x2, y2 := 0.0, 0.0, w, h
			if len(block.BBox) >= 4 {
				x1 = block.BBox[0] * w
				y1 = block.BBox[1] * h
				x2 = block.BBox[2] * w
				y2 = block.BBox[3] * h
			}
			results = append(results, map[string]any{
				"content":        text,
				"confidence":     math.Round(conf*100) / 100,
				"top_left_x":     math.Round(x1*10) / 10,
				"top_left_y":     math.Round(y1*10) / 10,
				"bottom_right_x": math.Round(x2*10) / 10,
				"bottom_right_y": math.Round(y2*10) / 10,
			})
		}
	}
	if len(results) == 0 && strings.TrimSpace(content) != "" {
		w, h := float64(info.Width), float64(info.Height)
		for i, line := range strings.Split(content, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "```") || strings.HasPrefix(line, "{") {
				continue
			}
			results = append(results, map[string]any{
				"content":        line,
				"confidence":     0.8,
				"top_left_x":     0.0,
				"top_left_y":     h * float64(i) / float64(len(strings.Split(content, "\n"))+1),
				"bottom_right_x": w,
				"bottom_right_y": h * float64(i+1) / float64(len(strings.Split(content, "\n"))+1),
			})
		}
	}
	return map[string]any{"ocr_result": results}, nil
}

// ---------------------------------------------------------------------------
// video-ocr
// ---------------------------------------------------------------------------

func handleVideoOCR(ctx *core.ExecContext) (map[string]any, error) {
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
	mode, _ := strParam(ctx.Params, "mode")
	if mode == "" {
		mode = "Subtitle"
	}
	model, err := loadWorkBuddyModel(true)
	if err != nil {
		return nil, err
	}
	maxFrames := 30
	interval := duration / float64(maxFrames)
	if interval < 0.5 {
		interval = 0.5
	}
	times := []float64{}
	for t := 0.0; t < duration && len(times) < maxFrames; t += interval {
		times = append(times, round3(t))
	}
	if len(times) == 0 {
		times = append(times, 0)
	}
	type ocrItem struct {
		Time  float64
		Text  string
		Label string
	}
	collected := []ocrItem{}
	const batchSize = 6
	for start := 0; start < len(times); start += batchSize {
		end := start + batchSize
		if end > len(times) {
			end = len(times)
		}
		frames := []sampledFrame{}
		for _, t := range times[start:end] {
			path, err := extractFrameAt(inputPath, t, 480, ctx.TempDir)
			if err != nil {
				continue
			}
			frames = append(frames, sampledFrame{Time: t, Path: path})
		}
		if len(frames) == 0 {
			continue
		}
		urls, err := frameDataURLs(frames, ctx.TempDir)
		if err != nil {
			return nil, err
		}
		labels := make([]string, 0, len(frames))
		for _, f := range frames {
			labels = append(labels, fmt.Sprintf("图片时间点 %.2f 秒", f.Time))
		}
		scope := "只识别画面中符合字幕特征的文字（通常是画面底部居中的对白字幕）。"
		if mode == "Detailed" {
			scope = "识别画面中所有文字，包括字幕、水印、台标、标题等，并标注类型。"
		}
		prompt := "以下是同一个视频在不同时间点抽取的画面，顺序为：\n" + strings.Join(labels, "\n") +
			"\n请对每张图做OCR，输出JSON对象：{\"items\":[{\"time\":时间点秒数,\"text\":\"识别出的文字，没有则为空字符串\",\"label\":\"Subtitle或Others\"}]}。" + scope + "只返回JSON。"
		content, _, err := chatCompletion(model, []map[string]any{visionMessage(prompt, urls)}, 2048, 0.1)
		if err != nil {
			continue
		}
		var parsed struct {
			Items []struct {
				Time  float64 `json:"time"`
				Text  string  `json:"text"`
				Label string  `json:"label"`
			} `json:"items"`
		}
		if err := parseModelJSON(content, &parsed); err != nil {
			continue
		}
		for i, item := range parsed.Items {
			label := item.Label
			if label == "" {
				label = "Subtitle"
			}
			t := item.Time
			if t < 0 || t > duration {
				if i < len(frames) {
					t = frames[i].Time
				}
			}
			collected = append(collected, ocrItem{Time: t, Text: strings.TrimSpace(item.Text), Label: label})
		}
	}
	sort.Slice(collected, func(i, j int) bool { return collected[i].Time < collected[j].Time })
	type subtitleSeg struct {
		Start float64
		End   float64
		Text  string
		Label string
	}
	merged := []subtitleSeg{}
	for _, item := range collected {
		if item.Text == "" {
			continue
		}
		if mode == "Subtitle" && item.Label == "Others" {
			continue
		}
		if len(merged) > 0 {
			last := &merged[len(merged)-1]
			if last.Text == item.Text && item.Time-last.End <= interval*1.6 {
				last.End = math.Min(item.Time+interval, duration)
				continue
			}
		}
		merged = append(merged, subtitleSeg{Start: item.Time, End: math.Min(item.Time+interval, duration), Text: item.Text, Label: item.Label})
	}
	subtitles := make([]any, 0, len(merged))
	for _, seg := range merged {
		entry := map[string]any{
			"start_time":    round3(seg.Start),
			"end_time":      round3(seg.End),
			"subtitle_text": seg.Text,
		}
		if mode == "Detailed" {
			label := seg.Label
			if label == "" {
				label = "Subtitle"
			}
			if label != "Subtitle" && label != "Others" {
				label = "Subtitle"
			}
			entry["text_label"] = label
		}
		subtitles = append(subtitles, entry)
	}
	return map[string]any{
		"duration":  duration,
		"subtitles": subtitles,
	}, nil
}

// ---------------------------------------------------------------------------
// Image / video quality evaluation
// ---------------------------------------------------------------------------

type imageStats struct {
	Brightness float64
	Contrast   float64
	Saturation float64
	Edge       float64
	Width      int
	Height     int
}

func computeImageStats(path string) (imageStats, error) {
	const size = 64
	raw, err := core.RunFFmpegOutput("-hide_banner", "-loglevel", "error", "-i", path, "-vf", fmt.Sprintf("scale=%d:%d:flags=area,format=rgb24", size, size), "-f", "rawvideo", "-")
	if err != nil {
		return imageStats{}, err
	}
	if len(raw) < size*size*3 {
		return imageStats{}, fmt.Errorf("无法读取图片像素")
	}
	lums := make([]float64, 0, size*size)
	sumLum, sumSat := 0.0, 0.0
	for i := 0; i < size*size; i++ {
		r := float64(raw[i*3]) / 255
		g := float64(raw[i*3+1]) / 255
		b := float64(raw[i*3+2]) / 255
		lum := 0.299*r + 0.587*g + 0.114*b
		lums = append(lums, lum*255)
		sumLum += lum * 255
		maxC := math.Max(r, math.Max(g, b))
		minC := math.Min(r, math.Min(g, b))
		if maxC > 0.02 {
			sumSat += (maxC - minC) / maxC
		}
	}
	avg := sumLum / float64(len(lums))
	variance := 0.0
	for _, lum := range lums {
		diff := lum - avg
		variance += diff * diff
	}
	std := math.Sqrt(variance / float64(len(lums)))
	edgeOut, err := core.RunFFmpegOutput("-hide_banner", "-loglevel", "error", "-i", path, "-vf", fmt.Sprintf("scale=%d:%d:flags=area,edgedetect=low=0.1:high=0.3,format=gray", size, size), "-f", "rawvideo", "-")
	edgeMean := 0.0
	if err == nil && len(edgeOut) >= size*size {
		sum := 0.0
		for _, v := range edgeOut[:size*size] {
			sum += float64(v)
		}
		edgeMean = sum / float64(size*size)
	}
	info, _ := probeMedia(path)
	return imageStats{
		Brightness: avg,
		Contrast:   math.Min(std*2.2, 100),
		Saturation: math.Min(sumSat/float64(len(lums))*100, 100),
		Edge:       math.Min(edgeMean*4, 100),
		Width:      info.Width,
		Height:     info.Height,
	}, nil
}

func clampScore(v float64) float64 {
	if math.IsNaN(v) {
		return 60
	}
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return math.Round(v*100) / 100
}

func handleEvaluateImageQuality(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	toolVersion, _ := strParam(ctx.Params, "tool_version")
	if toolVersion == "" {
		toolVersion = "standard"
	}
	items, ok, err := stringSliceParam(ctx.Params, "standard_evaluate_items")
	if err != nil {
		return nil, err
	}
	if !ok || len(items) == 0 {
		items = []string{"vqscore", "noise", "aesthetic", "blur"}
	}
	stats, statsErr := computeImageStats(inputPath)
	fallback := map[string]float64{
		"vqscore":       clampScore(stats.Edge*0.5 + stats.Contrast*0.3 + 20),
		"advcolor":      clampScore(stats.Saturation*0.5 + 40),
		"blockiness":    clampScore(70),
		"noise":         clampScore(100 - stats.Edge*0.3),
		"aesthetic":     clampScore(stats.Contrast*0.4 + stats.Saturation*0.3 + 30),
		"blur":          clampScore(stats.Edge),
		"cg":            clampScore(20),
		"contrast":      clampScore(stats.Contrast),
		"texture":       clampScore(stats.Edge*0.8 + 20),
		"brightness":    clampScore(stats.Brightness * 100 / 255),
		"overexposure":  clampScore(100 - math.Abs(stats.Brightness-160)*0.5),
		"hue":           clampScore(70),
		"saturation":    clampScore(stats.Saturation),
		"green":         clampScore(5),
		"cmartifacts":   clampScore(15),
		"aesthetics":    clampScore(stats.Contrast*0.4 + stats.Saturation*0.3 + 30),
		"artifacts":     clampScore(75),
		"overall":       clampScore(stats.Edge*0.4 + stats.Contrast*0.3 + 25),
		"professional":  clampScore(stats.Edge*0.4 + stats.Contrast*0.3 + 25),
	}
	targetDims := items
	if toolVersion == "professional" {
		targetDims = []string{"vqscore", "aesthetics", "artifacts", "blur", "noise", "overall"}
	}
	result := map[string]any{"tool_version": toolVersion}
	for _, dim := range targetDims {
		if v, ok := fallback[dim]; ok {
			result[dim] = clampScore(v)
		} else if statsErr == nil {
			result[dim] = clampScore(stats.Edge)
		} else {
			result[dim] = 60.0
		}
	}
	// Ask the multimodal model to refine the scores when available.
	if model, modelErr := loadWorkBuddyModel(true); modelErr == nil {
		if dataURL, urlErr := imageAsDataURL(inputPath, 1280, ctx.TempDir); urlErr == nil {
			prompt := "请对这张图片进行画质评估。需要评估的维度：" + strings.Join(targetDims, ", ") +
				"。每个维度给出0到100的分数（越高越好，noise/cmartifacts/overexposure/blockiness/cg/green 等表示问题严重程度的维度请按火山引擎画质评估语义给出分数：noise 越高表示噪声越少画质越好，blur 越高越清晰，aesthetic 越高越美观）。" +
				"只返回JSON对象，键为维度名，值为数字，例如 {\"vqscore\":82,\"blur\":78}。"
			content, _, callErr := chatCompletion(model, []map[string]any{visionMessage(prompt, []string{dataURL})}, 1024, 0.1)
			if callErr == nil {
				var scores map[string]any
				if parseModelJSON(content, &scores) == nil {
					for _, dim := range targetDims {
						if raw, ok := scores[dim]; ok {
							if v, ok := toFloat(raw); ok {
								result[dim] = clampScore(v)
							}
						}
					}
				}
			}
		}
	}
	return result, nil
}

func toFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		v, err := typed.Float64()
		return v, err == nil
	case string:
		text := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(typed), "%"))
		v, err := strconv.ParseFloat(text, 64)
		return v, err == nil
	}
	return 0, false
}

func handleAssessVideoQuality(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "video_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	if info.Duration <= 0 {
		return nil, fmt.Errorf("无法读取视频时长")
	}
	frames, err := sampleVideoFrames(inputPath, info.Duration, 6, 480, ctx.TempDir)
	if err != nil {
		return nil, err
	}
	score := 0.0
	model, modelErr := loadWorkBuddyModel(true)
	gotModelScore := false
	if modelErr == nil {
		if urls, urlErr := frameDataURLs(frames, ctx.TempDir); urlErr == nil {
			prompt := fmt.Sprintf("以下是同一个视频按时间均匀抽取的 %d 帧画面。请评估该视频的整体画质（清晰度、噪声、压缩伪影、曝光、色彩等），给出 VQScore 分数（0到100，越高画质越好）。只返回JSON：{\"vq_score\":分数}。", len(frames))
			content, _, callErr := chatCompletion(model, []map[string]any{visionMessage(prompt, urls)}, 512, 0.1)
			if callErr == nil {
				var parsed struct {
					VQScore any `json:"vq_score"`
				}
				if parseModelJSON(content, &parsed) == nil {
					if v, ok := toFloat(parsed.VQScore); ok {
						score = clampScore(v)
						gotModelScore = true
					}
				}
			}
		}
	}
	if !gotModelScore {
		total := 0.0
		count := 0
		for _, frame := range frames {
			if stats, err := computeImageStats(frame.Path); err == nil {
				total += clampScore(stats.Edge*0.5 + stats.Contrast*0.3 + 20)
				count++
			}
		}
		if count > 0 {
			score = total / float64(count)
		} else {
			score = 60
		}
	}
	return map[string]any{
		"duration": info.Duration,
		"vq_score": clampScore(score),
	}, nil
}

// ---------------------------------------------------------------------------
// Shared scene analysis via multimodal model
// ---------------------------------------------------------------------------

type sceneInsight struct {
	Index       int
	Start       float64
	End         float64
	Title       string
	Summary     string
	Dialogue    string
	OCR         string
	Score       float64
	Tags        []string
	FramePath   string
	VideoIndex  int
}

func scoreVideoScenes(ctx *core.ExecContext, model wbModel, inputPath string, info mediaProbe, videoIndex int, maxSegments int, extraPrompt string) ([]sceneInsight, error) {
	if info.Duration <= 0 {
		return nil, fmt.Errorf("无法读取视频时长")
	}
	if maxSegments <= 0 {
		maxSegments = 24
	}
	sceneTimes, _ := detectSceneTimes(inputPath, 0.28, 200)
	minDur := 2.0
	if info.Duration < 6 {
		minDur = 0.5
	}
	maxDur := 20.0
	segs := buildSegments(info.Duration, sceneTimes, minDur, maxDur)
	for len(segs) > maxSegments {
		// Merge the shortest adjacent pair to keep the frame budget bounded.
		bestIdx, bestLen := 0, math.MaxFloat64
		for i := 0; i < len(segs)-1; i++ {
			length := (segs[i][1] - segs[i][0]) + (segs[i+1][1] - segs[i+1][0])
			if length < bestLen {
				bestLen = length
				bestIdx = i
			}
		}
		merged := [2]float64{segs[bestIdx][0], segs[bestIdx+1][1]}
		segs = append(segs[:bestIdx], append([][2]float64{merged}, segs[bestIdx+2:]...)...)
	}
	insights := make([]sceneInsight, 0, len(segs))
	for i, seg := range segs {
		mid := (seg[0] + seg[1]) / 2
		path, err := extractFrameAt(inputPath, mid, 400, ctx.TempDir)
		if err != nil {
			continue
		}
		kind := "video"
		if !info.HasVideo {
			kind = "audio"
		}
		_ = kind
		insights = append(insights, sceneInsight{
			Index:      i,
			Start:      round3(seg[0]),
			End:        round3(seg[1]),
			FramePath:  path,
			VideoIndex: videoIndex,
		})
	}
	if len(insights) == 0 {
		return nil, fmt.Errorf("无法抽取视频关键帧")
	}
	const batchSize = 6
	for start := 0; start < len(insights); start += batchSize {
		end := start + batchSize
		if end > len(insights) {
			end = len(insights)
		}
		batch := insights[start:end]
		urls := []string{}
		labels := []string{}
		for _, in := range batch {
			url, err := imageAsDataURL(in.FramePath, 0, ctx.TempDir)
			if err != nil {
				url = ""
			}
			urls = append(urls, url)
			labels = append(labels, fmt.Sprintf("片段index=%d，时间 %.2f 秒至 %.2f 秒", in.Index, in.Start, in.End))
		}
		prompt := "以下是一个视频按时间顺序抽取的关键帧，每张图对应一个片段：\n" + strings.Join(labels, "\n") +
			"\n请分析每个片段的内容。" + extraPrompt +
			"\n只返回JSON对象：{\"items\":[{\"index\":片段index整数,\"title\":\"简短标题\",\"summary\":\"画面与内容描述\",\"dialogue\":\"片段中的对话或旁白文本，没有则留空\",\"ocr\":\"画面中出现的文字/字幕，没有则留空\",\"score\":1到5的高光评分数字,\"tags\":[\"标签\"]}]}。必须为每个index都输出一项。"
		content, _, err := chatCompletion(model, []map[string]any{visionMessage(prompt, urls)}, 3072, 0.2)
		if err != nil {
			continue
		}
		var parsed struct {
			Items []struct {
				Index    int      `json:"index"`
				Title    string   `json:"title"`
				Summary  string   `json:"summary"`
				Dialogue string   `json:"dialogue"`
				OCR      string   `json:"ocr"`
				Score    any      `json:"score"`
				Tags     []string `json:"tags"`
			} `json:"items"`
		}
		if err := parseModelJSON(content, &parsed); err != nil {
			continue
		}
		for _, item := range parsed.Items {
			for i := range batch {
				if batch[i].Index != item.Index {
					continue
				}
				if s, ok := toFloat(item.Score); ok && s > 0 {
					if s > 5 {
						s = s / 20
					}
					batch[i].Score = math.Round(clampRange(s, 1, 5)*10) / 10
				}
				batch[i].Title = strings.TrimSpace(item.Title)
				batch[i].Summary = strings.TrimSpace(item.Summary)
				batch[i].Dialogue = strings.TrimSpace(item.Dialogue)
				batch[i].OCR = strings.TrimSpace(item.OCR)
				batch[i].Tags = item.Tags
			}
		}
	}
	for i := range insights {
		if insights[i].Score <= 0 {
			insights[i].Score = 3
		}
		if insights[i].Title == "" {
			insights[i].Title = fmt.Sprintf("片段 %d", i+1)
		}
		if insights[i].Summary == "" {
			insights[i].Summary = fmt.Sprintf("视频片段 %.1fs - %.1fs", insights[i].Start, insights[i].End)
		}
	}
	return insights, nil
}

func persistToOutput(ctx *core.ExecContext, tempPath, command, ext string) string {
	if strings.TrimSpace(tempPath) == "" {
		return ""
	}
	out, err := outputPath(ctx, command, ext)
	if err != nil {
		return tempPath
	}
	data, err := os.ReadFile(tempPath)
	if err != nil {
		return tempPath
	}
	if err := os.WriteFile(out, data, 0o644); err != nil {
		return tempPath
	}
	return out
}

func clampRange(v, min, max float64) float64 {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

// ---------------------------------------------------------------------------
// analyze-video-highlights
// ---------------------------------------------------------------------------

func handleAnalyzeVideoHighlights(ctx *core.ExecContext) (map[string]any, error) {
	videoURLs, ok, err := stringSliceParam(ctx.Params, "video_urls")
	if err != nil {
		return nil, err
	}
	if !ok || len(videoURLs) == 0 {
		return nil, fmt.Errorf("video_urls 至少需要 1 个视频地址")
	}
	modelName, _ := strParam(ctx.Params, "model")
	mode, _ := strParam(ctx.Params, "mode")
	model, err := loadWorkBuddyModel(true)
	if err != nil {
		return nil, err
	}
	extra := ""
	if modelName == "Game" {
		extra = "这是小游戏高光识别任务，需要关注连击、通关、极限操作等精彩瞬间。"
		if info, ok, err := objectParam(ctx.Params, "minigame_info"); err == nil && ok {
			name, _ := strParam(info, "name")
			play, _ := strParam(info, "play_definition")
			hl, _ := strParam(info, "highlight_definition")
			extra += fmt.Sprintf(" 游戏名称:%s；玩法:%s；高光定义:%s。", name, play, hl)
		}
	} else {
		extra = "这是短剧高光识别任务，需要关注钩子点、反转、冲突、亲密等高光片段。"
	}
	_ = mode
	durationTotal := 0.0
	highlightInfo := []any{}
	for vIdx, videoURL := range videoURLs {
		if vIdx >= 3 {
			break
		}
		inputPath, err := materializeValue(ctx, videoURL)
		if err != nil {
			continue
		}
		info, err := probeMedia(inputPath)
		if err != nil {
			continue
		}
		durationTotal += info.Duration
		insights, err := scoreVideoScenes(ctx, model, inputPath, info, vIdx, 20, extra)
		if err != nil {
			continue
		}
		for _, in := range insights {
			highlightInfo = append(highlightInfo, map[string]any{
				"start_time":         in.Start,
				"end_time":           in.End,
				"score":              in.Score,
				"description":        in.Summary,
				"ocr":                in.OCR,
				"source_video_index": vIdx,
			})
		}
	}
	return map[string]any{
		"duration":      round3(durationTotal),
		"highlight_info": highlightInfo,
	}, nil
}

// ---------------------------------------------------------------------------
// analyze-video-storyline
// ---------------------------------------------------------------------------

func handleAnalyzeVideoStoryline(ctx *core.ExecContext) (map[string]any, error) {
	videoURLs, ok, err := stringSliceParam(ctx.Params, "video_urls")
	if err != nil {
		return nil, err
	}
	if !ok || len(videoURLs) == 0 {
		return nil, fmt.Errorf("video_urls 至少需要 1 个视频地址")
	}
	enableSnapshot, _ := boolParam(ctx.Params, "enable_snapshot", false)
	model, err := loadWorkBuddyModel(true)
	if err != nil {
		return nil, err
	}
	sourceInfo := []any{}
	clips := []any{}
	highlights := []any{}
	durationTotal := 0.0
	clipIndex := 0
	for vIdx, videoURL := range videoURLs {
		if vIdx >= 5 {
			break
		}
		inputPath, err := materializeValue(ctx, videoURL)
		if err != nil {
			continue
		}
		info, err := probeMedia(inputPath)
		if err != nil {
			continue
		}
		durationTotal += info.Duration
		insights, err := scoreVideoScenes(ctx, model, inputPath, info, vIdx, 16, "这是剧情故事线分析任务，需要输出剧情发展、人物对话与片段精彩度评分。")
		if err != nil {
			continue
		}
		tagsSet := map[string]bool{}
		tags := []string{}
		topScore := 0.0
		topTitle, topSummary := "", ""
		highIdx := []int{}
		for _, in := range insights {
			clip := map[string]any{
				"clip_index":         clipIndex,
				"source_video_index": vIdx,
				"clip_title":         in.Title,
				"clip_summary":       in.Summary,
				"clip_dialogue":      in.Dialogue,
				"clip_score":         in.Score,
				"clip_start_time":    in.Start,
				"clip_end_time":      in.End,
			}
			if enableSnapshot {
				clip["clip_snapshot_url"] = persistToOutput(ctx, in.FramePath, "storyline-snapshot", ".jpg")
			}
			if in.Score >= 4 {
				highIdx = append(highIdx, clipIndex)
			}
			if in.Score > topScore {
				topScore = in.Score
				topTitle = in.Title
				topSummary = in.Summary
			}
			for _, tag := range in.Tags {
				tag = strings.TrimSpace(tag)
				if tag != "" && !tagsSet[tag] {
					tagsSet[tag] = true
					tags = append(tags, tag)
				}
			}
			clips = append(clips, clip)
			clipIndex++
		}
		if len(highIdx) > 0 {
			if len(highIdx) > 5 {
				highIdx = highIdx[:5]
			}
			highlights = append(highlights, map[string]any{
				"highlight_index":      len(highlights),
				"highlight_title":      topTitle,
				"highlight_summary":    topSummary,
				"highlight_clips_index": highIdx,
			})
		}
		sourceInfo = append(sourceInfo, map[string]any{
			"source_video_index":   vIdx,
			"source_video_url":     videoURL,
			"source_video_title":   topTitle,
			"source_video_summary": topSummary,
			"source_video_tag":     tags,
		})
	}
	return map[string]any{
		"duration":            round3(durationTotal),
		"source_video_info":   sourceInfo,
		"storyline_clips":     clips,
		"storyline_highlights": highlights,
	}, nil
}

// ---------------------------------------------------------------------------
// drama-script
// ---------------------------------------------------------------------------

func handleDramaScript(ctx *core.ExecContext) (map[string]any, error) {
	videoURLs, ok, err := stringSliceParam(ctx.Params, "video_urls")
	if err != nil {
		return nil, err
	}
	if !ok || len(videoURLs) == 0 {
		return nil, fmt.Errorf("video_urls 至少需要 1 个视频地址")
	}
	model, err := loadWorkBuddyModel(true)
	if err != nil {
		return nil, err
	}
	durationTotal := 0.0
	scenes := []any{}
	sceneIndex := 0
	for vIdx, videoURL := range videoURLs {
		if vIdx >= 3 {
			break
		}
		inputPath, err := materializeValue(ctx, videoURL)
		if err != nil {
			continue
		}
		info, err := probeMedia(inputPath)
		if err != nil {
			continue
		}
		durationTotal += info.Duration
		insights, err := scoreVideoScenes(ctx, model, inputPath, info, vIdx, 16, "这是短剧剧本还原任务，请提取场景地点、出场人物、对白和情节概要。")
		if err != nil {
			continue
		}
		for _, in := range insights {
			dialogues := []any{}
			if strings.TrimSpace(in.Dialogue) != "" {
				lines := strings.Split(in.Dialogue, "\n")
				for _, line := range lines {
					line = strings.TrimSpace(line)
					if line == "" {
						continue
					}
					character := ""
					content := line
					for _, sep := range []string{"：", ":"} {
						if idx := strings.Index(line, sep); idx > 0 && idx <= 8 {
							character = strings.TrimSpace(line[:idx])
							content = strings.TrimSpace(line[idx+len(sep):])
							break
						}
					}
					dialogues = append(dialogues, map[string]any{
						"character": character,
						"content":   content,
					})
				}
			}
			scenes = append(scenes, map[string]any{
				"scene_index":        sceneIndex,
				"source_video_index": vIdx,
				"start_time":         in.Start,
				"end_time":           in.End,
				"title":              in.Title,
				"summary":            in.Summary,
				"location":           "",
				"characters":         []any{},
				"dialogues":          dialogues,
			})
			sceneIndex++
		}
	}
	payload := map[string]any{
		"duration":   round3(durationTotal),
		"video_urls": videoURLs,
		"scenes":     scenes,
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
	out, err := outputPath(ctx, "drama-script", ".json.gz")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(out, buf.Bytes(), 0o644); err != nil {
		return nil, err
	}
	return map[string]any{
		"drama_script_task_id": nil,
		"duration":             round3(durationTotal),
		"result_url":           out,
	}, nil
}

// ---------------------------------------------------------------------------
// smart-crop-image
// ---------------------------------------------------------------------------

func handleSmartCropImage(ctx *core.ExecContext) (map[string]any, error) {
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
	targetW, _ := intParamDefault(ctx.Params, "target_width", 100)
	targetH, _ := intParamDefault(ctx.Params, "target_height", 100)
	if targetW < 1 {
		targetW = 1
	}
	if targetH < 1 {
		targetH = 1
	}
	strategy, _ := strParam(ctx.Params, "crop_strategy")
	if strategy == "" {
		strategy = "top_crop"
	}
	strength, _ := floatParamDefault(ctx.Params, "frosted_glass_strength", 100)
	// Ask the vision model to locate the main face.
	faceFound := false
	faceCX, faceCY := float64(w)/2, float64(h)/2
	if model, modelErr := loadWorkBuddyModel(true); modelErr == nil {
		if dataURL, urlErr := imageAsDataURL(inputPath, 1280, ctx.TempDir); urlErr == nil {
			prompt := "请找出图片中最主要的人脸（或动漫角色脸部）区域，只返回JSON：{\"found\":true,\"bbox\":[x1,y1,x2,y2]}，bbox为归一化坐标0到1；如果没有检测到人脸，返回 {\"found\":false}。"
			if content, _, callErr := chatCompletion(model, []map[string]any{visionMessage(prompt, []string{dataURL})}, 256, 0.1); callErr == nil {
				var parsed struct {
					Found bool      `json:"found"`
					BBox  []float64 `json:"bbox"`
				}
				if parseModelJSON(content, &parsed) == nil && parsed.Found && len(parsed.BBox) >= 4 {
					faceFound = true
					faceCX = (parsed.BBox[0] + parsed.BBox[2]) / 2 * float64(w)
					faceCY = (parsed.BBox[1] + parsed.BBox[3]) / 2 * float64(h)
				}
			}
		}
	}
	targetRatio := float64(targetW) / float64(targetH)
	out, err := outputPath(ctx, "smart-crop-image", ".png")
	if err != nil {
		return nil, err
	}
	args := []string{"-y", "-hide_banner", "-loglevel", "error", "-i", inputPath}
	if !faceFound && strategy == "frosted_glass_fill" {
		blur := math.Max(8, math.Min(60, strength/2))
		complex := fmt.Sprintf(
			"[0:v]split=2[bg][fg];[bg]scale=%d:%d:force_original_aspect_ratio=increase:flags=bicubic,crop=%d:%d,boxblur=%s:2[bgv];[fg]scale=%d:%d:force_original_aspect_ratio=decrease:flags=lanczos[fgs];[bgv][fgs]overlay=(W-w)/2:(H-h)/2[outv]",
			targetW, targetH, targetW, targetH, formatFloat(blur), targetW, targetH,
		)
		args = append(args, "-filter_complex", complex, "-map", "[outv]")
	} else {
		var cw, ch, cx, cy float64
		if faceFound {
			cw = float64(w)
			ch = cw / targetRatio
			if ch > float64(h) {
				ch = float64(h)
				cw = ch * targetRatio
			}
			cx = clampRange(faceCX-cw/2, 0, float64(w)-cw)
			cy = clampRange(faceCY-ch/2, 0, float64(h)-ch)
		} else {
			cw = float64(w)
			ch = cw / targetRatio
			if ch > float64(h) {
				ch = float64(h)
				cw = ch * targetRatio
			}
			cx = (float64(w) - cw) / 2
			cy = 0
			if strategy == "center_crop" {
				cy = (float64(h) - ch) / 2
			}
		}
		filter := fmt.Sprintf("crop=%d:%d:%d:%d,scale=%d:%d:flags=lanczos", int(cw), int(ch), int(cx), int(cy), targetW, targetH)
		args = append(args, "-vf", filter)
	}
	args = append(args, "-frames:v", "1", out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	return imageResult(out), nil
}

// ---------------------------------------------------------------------------
// video-understand-router
// ---------------------------------------------------------------------------

func handleVideoUnderstandRouter(ctx *core.ExecContext) (map[string]any, error) {
	videoURLs, ok, err := stringSliceParam(ctx.Params, "video_urls")
	if err != nil {
		return nil, err
	}
	if !ok || len(videoURLs) == 0 {
		return nil, fmt.Errorf("video_urls 至少需要 1 个视频地址")
	}
	prompt, err := reqStr(ctx.Params, "prompt")
	if err != nil {
		return nil, err
	}
	level, _ := strParam(ctx.Params, "level")
	if level == "" {
		level = "Economy"
	}
	fps := 1.0
	maxSnapshot := 0
	if manual, ok, err := objectParam(ctx.Params, "manual_option"); err == nil && ok {
		if v, ok, _ := floatParam(manual, "fps"); ok && v > 0 {
			fps = clampRange(v, 0.2, 5.0)
		}
		if v, ok, _ := intParam(manual, "max_snapshot_number"); ok && v > 0 {
			maxSnapshot = v
		}
	}
	_ = fps
	model, err := loadWorkBuddyModel(true)
	if err != nil {
		return nil, err
	}
	contents := []any{}
	durationTotal := 0.0
	totalIn, totalOut, totalTokens := 0, 0, 0
	for _, videoURL := range videoURLs {
		inputPath, err := materializeValue(ctx, videoURL)
		if err != nil {
			contents = append(contents, "")
			continue
		}
		info, err := probeMedia(inputPath)
		if err != nil {
			contents = append(contents, "")
			continue
		}
		durationTotal += info.Duration
		budget := 16
		switch level {
		case "Balanced":
			budget = 24
		case "Quality":
			budget = 36
		}
		if maxSnapshot > 0 && maxSnapshot < budget {
			budget = maxSnapshot
		}
		frames, err := sampleVideoFrames(inputPath, info.Duration, budget, 420, ctx.TempDir)
		if err != nil {
			contents = append(contents, "")
			continue
		}
		var answers []string
		const batchSize = 6
		for start := 0; start < len(frames); start += batchSize {
			end := start + batchSize
			if end > len(frames) {
				end = len(frames)
			}
			batch := frames[start:end]
			urls, err := frameDataURLs(batch, ctx.TempDir)
			if err != nil {
				continue
			}
			labels := []string{}
			for _, f := range batch {
				labels = append(labels, fmt.Sprintf("%.2f秒", f.Time))
			}
			msg := fmt.Sprintf("这是一个视频按时间抽取的画面（时间点：%s）。用户指令：%s\n请结合画面内容与用户指令作答，输出简洁准确的分析结果。", strings.Join(labels, "、"), prompt)
			answer, usage, callErr := chatCompletion(model, []map[string]any{visionMessage(msg, urls)}, 1536, 0.2)
			if usage != nil {
				if v, ok := toFloat(usage["prompt_tokens"]); ok {
					totalIn += int(v)
				}
				if v, ok := toFloat(usage["completion_tokens"]); ok {
					totalOut += int(v)
				}
				if v, ok := toFloat(usage["total_tokens"]); ok {
					totalTokens += int(v)
				}
			}
			if callErr == nil && answer != "" {
				answers = append(answers, answer)
			}
		}
		contents = append(contents, strings.Join(answers, "\n"))
	}
	if totalTokens == 0 {
		totalTokens = totalIn + totalOut
	}
	return map[string]any{
		"contents":  contents,
		"duration":  round3(durationTotal),
		"token_usage": map[string]any{
			"input_tokens":  totalIn,
			"output_tokens": totalOut,
			"total_tokens":  totalTokens,
		},
	}, nil
}

// ---------------------------------------------------------------------------
// Highlight generation (movie / microdrama / minigame)
// ---------------------------------------------------------------------------

func cutVideoWindow(inputPath string, start, end float64, out string) error {
	args := []string{"-y", "-hide_banner", "-loglevel", "error", "-ss", formatFloat(start), "-i", inputPath, "-t", formatFloat(end - start)}
	args = append(args, h264EncodeArgs("2500k")...)
	info, _ := probeMedia(inputPath)
	if info.HasAudio {
		args = append(args, "-c:a", "aac", "-b:a", "128k")
	} else {
		args = append(args, "-an")
	}
	args = append(args, out)
	_, err := core.RunFFmpeg(args...)
	return err
}

func concatVideoFiles(paths []string, out string) error {
	if len(paths) == 0 {
		return fmt.Errorf("没有可拼接的片段")
	}
	if len(paths) == 1 {
		data, err := os.ReadFile(paths[0])
		if err != nil {
			return err
		}
		return os.WriteFile(out, data, 0o644)
	}
	args := []string{"-y", "-hide_banner", "-loglevel", "error"}
	for _, path := range paths {
		args = append(args, "-i", path)
	}
	parts := []string{}
	labels := ""
	for i := range paths {
		parts = append(parts, fmt.Sprintf("[%d:v]scale=1280:720:force_original_aspect_ratio=decrease,pad=1280:720:(ow-iw)/2:(oh-ih)/2,setsar=1,fps=30[v%d]", i, i))
		labels += fmt.Sprintf("[v%d]", i)
	}
	parts = append(parts, fmt.Sprintf("%sconcat=n=%d:v=1:a=0[outv]", labels, len(paths)))
	args = append(args, "-filter_complex", strings.Join(parts, ";"), "-map", "[outv]", "-an")
	args = append(args, h264EncodeArgs("2500k")...)
	args = append(args, out)
	_, err := core.RunFFmpeg(args...)
	return err
}

func handleGenerateHighlights(ctx *core.ExecContext, command string) (map[string]any, error) {
	// Collect input videos.
	videoURLs := []string{}
	if command == "generate-highlights-movie" {
		if url, ok := strParam(ctx.Params, "video_url"); ok {
			videoURLs = append(videoURLs, url)
		}
	} else {
		urls, _, _ := stringSliceParam(ctx.Params, "video_urls")
		videoURLs = append(videoURLs, urls...)
	}
	if len(videoURLs) == 0 {
		return nil, fmt.Errorf("缺少输入视频")
	}
	enableGenerate, _ := boolParam(ctx.Params, "enable_generate_video", true)
	enablePoster, _ := boolParam(ctx.Params, "enable_return_poster", false)
	model, err := loadWorkBuddyModel(true)
	if err != nil {
		return nil, err
	}
	// Analyze the first video (or up to 2) for highlight candidates.
	type candidate struct {
		VideoIndex int
		Start      float64
		End        float64
		Score      float64
		Title      string
		Summary    string
		Tags       []string
	}
	candidates := []candidate{}
	durationTotal := 0.0
	paths := []string{}
	for vIdx, videoURL := range videoURLs {
		if vIdx >= 2 {
			break
		}
		inputPath, err := materializeValue(ctx, videoURL)
		if err != nil {
			continue
		}
		info, err := probeMedia(inputPath)
		if err != nil {
			continue
		}
		paths = append(paths, inputPath)
		durationTotal += info.Duration
		extra := "这是高光片段识别任务，请为每个片段打1到5分（越高越精彩）。"
		if command == "generate-highlights-minigame" {
			extra = "这是小游戏高光识别任务，关注连击、通关、极限操作等精彩瞬间，请为每个片段打1到5分。"
		}
		insights, err := scoreVideoScenes(ctx, model, inputPath, info, len(paths)-1, 16, extra)
		if err != nil {
			continue
		}
		for _, in := range insights {
			candidates = append(candidates, candidate{VideoIndex: len(paths) - 1, Start: in.Start, End: in.End, Score: in.Score, Title: in.Title, Summary: in.Summary, Tags: in.Tags})
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("未能识别出可用的高光片段")
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Score == candidates[j].Score {
			return i < j
		}
		return candidates[i].Score > candidates[j].Score
	})
	maxDur := 60.0
	if command == "generate-highlights-movie" {
		if params, ok, err := objectParam(ctx.Params, "highlight_cuts_param"); err == nil && ok {
			if v, ok, _ := floatParam(params, "max_duration"); ok && v > 0 {
				maxDur = clampRange(v, 5, 600)
			}
		}
	}
	selected := []candidate{}
	totalDur := 0.0
	for _, c := range candidates {
		length := c.End - c.Start
		if length <= 0 {
			continue
		}
		if totalDur+length > maxDur && len(selected) > 0 {
			continue
		}
		selected = append(selected, c)
		totalDur += length
		if command == "generate-highlights-movie" {
			if totalDur >= maxDur {
				break
			}
		} else if len(selected) >= 6 || totalDur >= 60 {
			break
		}
	}
	if len(selected) == 0 {
		selected = append(selected, candidates[0])
	}
	// Build output video if requested.
	outputVideo := ""
	var clipsMeta []any
	cutStart := 0.0
	if enableGenerate {
		clipPaths := []string{}
		for i, c := range selected {
			clipPath := filepath.Join(ctx.TempDir, fmt.Sprintf("hl-%d-%d.mp4", time.Now().UnixNano(), i))
			if err := cutVideoWindow(paths[c.VideoIndex], c.Start, c.End, clipPath); err != nil {
				continue
			}
			clipPaths = append(clipPaths, clipPath)
			clipsMeta = append(clipsMeta, map[string]any{
				"cut_start_time":    round3(cutStart),
				"cut_end_time":      round3(cutStart + c.End - c.Start),
				"source_start_time": round3(c.Start),
				"source_end_time":   round3(c.End),
				"source_video_index": c.VideoIndex,
				"score":             c.Score,
				"type":              "HighlightClip",
				"clip_type":         "HighlightClip",
				"tags":              c.Tags,
			})
			cutStart += c.End - c.Start
		}
		if len(clipPaths) > 0 {
			out, err := outputPath(ctx, command, ".mp4")
			if err != nil {
				return nil, err
			}
			if err := concatVideoFiles(clipPaths, out); err != nil {
				return nil, err
			}
			outputVideo = out
		}
	}
	poster := ""
	if enablePoster && len(paths) > 0 {
		if p, err := extractFrameAt(paths[selected[0].VideoIndex], selected[0].Start, 640, ctx.TempDir); err == nil {
			poster = persistToOutput(ctx, p, command+"-poster", ".jpg")
		}
	}
	sizeBytes := int64(0)
	if outputVideo != "" {
		if stat, err := os.Stat(outputVideo); err == nil {
			sizeBytes = stat.Size()
		}
	}
	title := ""
	if len(selected) > 0 {
		title = selected[0].Title
	}
	switch command {
	case "generate-highlights-movie":
		cuts := []any{}
		if outputVideo != "" {
			cuts = append(cuts, map[string]any{
				"title":     title,
				"video_url": outputVideo,
				"duration":  round3(cutStart),
				"size":      sizeBytes,
				"clips":     clipsMeta,
			})
		}
		videoURLsOut := []any{}
		if outputVideo != "" {
			videoURLsOut = append(videoURLsOut, outputVideo)
		}
		return map[string]any{
			"input_duration":  round3(durationTotal),
			"result_cuts_info": cuts,
			"video_urls":      videoURLsOut,
		}, nil
	case "generate-highlights-minigame":
		mix := []any{}
		videoURLsOut := []any{}
		if outputVideo != "" {
			mix = append(mix, map[string]any{
				"mixvideo_index": 0,
				"video_url":      outputVideo,
				"clips":          clipsMeta,
			})
			videoURLsOut = append(videoURLsOut, outputVideo)
		}
		return map[string]any{
			"duration":      round3(durationTotal),
			"mixvideo_info": mix,
			"video_urls":    videoURLsOut,
		}, nil
	default: // microdrama
		mix := []any{}
		videoURLsOut := []any{}
		if outputVideo != "" {
			entry := map[string]any{
				"mixvideo_index": 0,
				"video_url":      outputVideo,
				"duration":       round3(cutStart),
				"size":           sizeBytes,
				"clips":          clipsMeta,
			}
			if poster != "" {
				entry["poster_url"] = poster
			}
			mix = append(mix, entry)
			videoURLsOut = append(videoURLsOut, outputVideo)
		}
		storyboard := []any{}
		for _, c := range selected {
			storyboard = append(storyboard, map[string]any{
				"start_time":         round3(c.Start),
				"end_time":           round3(c.End),
				"score":              c.Score,
				"source_video_index": c.VideoIndex,
				"tags":               c.Tags,
				"ocr":                "",
			})
		}
		return map[string]any{
			"duration":        round3(durationTotal),
			"mixvideo_info":   mix,
			"storyboard_info": storyboard,
			"video_urls":      videoURLsOut,
		}, nil
	}
}

// Keep imports referenced when optional helpers change.
var (
	_ = md5.Sum
	_ = hex.EncodeToString
	_ = exec.Command
)

// ---------------------------------------------------------------------------
// face-blur-image
// ---------------------------------------------------------------------------

func handleFaceBlurImage(ctx *core.ExecContext) (map[string]any, error) {
	inputPath, _, err := materialize(ctx, "image_url")
	if err != nil {
		return nil, err
	}
	info, err := probeMedia(inputPath)
	if err != nil {
		return nil, err
	}
	if info.Width <= 0 || info.Height <= 0 {
		return nil, fmt.Errorf("无法读取图片尺寸")
	}
	shape, _ := strParam(ctx.Params, "blur_shape")
	if shape == "" {
		shape = "circle"
	}
	step, _ := intParamDefault(ctx.Params, "mosaic_step", 12)
	if step < 5 {
		step = 5
	}
	threshold, _ := floatParamDefault(ctx.Params, "face_detect_thresh", 0.9)
	format := "webp"
	if v, ok := strParam(ctx.Params, "output_format"); ok {
		format = v
	}
	ext := imageFormatExt(format, inputPath)
	out, err := outputPath(ctx, "face-blur-image", ext)
	if err != nil {
		return nil, err
	}
	model, err := loadWorkBuddyModel(true)
	if err != nil {
		return nil, err
	}
	dataURL, err := imageAsDataURL(inputPath, 1600, ctx.TempDir)
	if err != nil {
		return nil, err
	}
	prompt := "请检测图片中所有人脸（包括真人脸和动漫人脸）。只返回JSON对象：{\"faces\":[{\"bbox\":[x1,y1,x2,y2],\"confidence\":0.95}]}，bbox为归一化坐标0到1，分别表示左上角x、左上角y、右下角x、右下角y；没有检测到人脸时返回 {\"faces\":[]}。"
	content, _, err := chatCompletion(model, []map[string]any{visionMessage(prompt, []string{dataURL})}, 1024, 0.1)
	if err != nil {
		return nil, err
	}
	type faceBox struct {
		x1, y1, x2, y2 int
		conf           float64
	}
	faces := []faceBox{}
	var parsed struct {
		Faces []struct {
			BBox       []float64 `json:"bbox"`
			Confidence float64   `json:"confidence"`
		} `json:"faces"`
	}
	if err := parseModelJSON(content, &parsed); err == nil {
		w, h := float64(info.Width), float64(info.Height)
		for _, f := range parsed.Faces {
			if len(f.BBox) < 4 {
				continue
			}
			conf := f.Confidence
			if conf <= 0 {
				conf = 0.9
			}
			if conf > 1 {
				conf = conf / 100
			}
			if conf < threshold {
				continue
			}
			x1 := int(math.Round(clampRange(f.BBox[0], 0, 1) * w))
			y1 := int(math.Round(clampRange(f.BBox[1], 0, 1) * h))
			x2 := int(math.Round(clampRange(f.BBox[2], 0, 1) * w))
			y2 := int(math.Round(clampRange(f.BBox[3], 0, 1) * h))
			x1 = clampInt(x1, 0, info.Width-2)
			y1 = clampInt(y1, 0, info.Height-2)
			x2 = clampInt(x2, x1+2, info.Width)
			y2 = clampInt(y2, y1+2, info.Height)
			if x2-x1 < 4 || y2-y1 < 4 {
				continue
			}
			faces = append(faces, faceBox{x1: x1, y1: y1, x2: x2, y2: y2, conf: math.Round(conf*100) / 100})
		}
	}
	args := []string{"-y", "-hide_banner", "-loglevel", "error", "-i", inputPath}
	if len(faces) == 0 {
		args = append(args, "-frames:v", "1")
		args = append(args, imageEncodeArgs(out, 0, false)...)
		args = append(args, out)
		if _, err := core.RunFFmpeg(args...); err != nil {
			return nil, err
		}
		result := imageResult(out)
		result["face_count"] = 0
		result["face_location"] = []any{}
		return result, nil
	}
	locations := make([]any, 0, len(faces))
	var complex strings.Builder
	splitLabels := "[base]"
	for i := range faces {
		splitLabels += fmt.Sprintf("[r%d]", i)
	}
	complex.WriteString(fmt.Sprintf("[0:v]split=%d%s", len(faces)+1, splitLabels))
	for i, f := range faces {
		w, h := f.x2-f.x1, f.y2-f.y1
		chain := fmt.Sprintf("[r%d]crop=%d:%d:%d:%d,pixelize=width=%d:height=%d", i, w, h, f.x1, f.y1, step, step)
		if shape == "circle" {
			radius := minInt(w, h) / 2
			if radius < 1 {
				radius = 1
			}
			chain += fmt.Sprintf(",format=rgba,geq=r='r(X,Y)':g='g(X,Y)':b='b(X,Y)':a='if(lte(hypot(X-%d/2,Y-%d/2),%d),255,0)'", w/2, h/2, radius)
		}
		chain += fmt.Sprintf("[p%d]", i)
		complex.WriteString(";" + chain)
		locations = append(locations, map[string]any{
			"top_left_x":     f.x1,
			"top_left_y":     f.y1,
			"bottom_right_x": f.x2,
			"bottom_right_y": f.y2,
			"confidence":     f.conf,
		})
	}
	current := "[base]"
	for i, f := range faces {
		next := fmt.Sprintf("[t%d]", i)
		if i == len(faces)-1 {
			next = "[outv]"
		}
		complex.WriteString(fmt.Sprintf(";%s[p%d]overlay=%d:%d%s", current, i, f.x1, f.y1, next))
		current = next
	}
	args = append(args, "-filter_complex", complex.String(), "-map", "[outv]")
	args = append(args, imageEncodeArgs(out, 0, false)...)
	args = append(args, out)
	if _, err := core.RunFFmpeg(args...); err != nil {
		return nil, err
	}
	result := imageResult(out)
	result["face_count"] = len(faces)
	result["face_location"] = locations
	return result, nil
}
