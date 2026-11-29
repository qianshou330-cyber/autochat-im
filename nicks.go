package main

import (
	"math/rand"
	"strings"
)

const (
	DefaultNickCollectCount = 300
	MaxNickCollectCount     = 2000
)

var cnSurnames = []string{
	"陈", "林", "张", "李", "王", "刘", "赵", "周", "吴", "徐",
	"孙", "胡", "朱", "高", "何", "郭", "马", "罗", "梁", "宋",
	"郑", "谢", "韩", "唐", "冯", "于", "董", "程", "曹", "袁",
	"邓", "许", "傅", "沈", "曾", "彭", "吕", "苏", "卢", "蒋",
	"蔡", "丁", "魏", "薛", "叶", "余", "潘", "杜", "戴", "夏",
	"钟", "汪", "田", "任", "姜", "范", "方", "石", "姚", "谭",
	"廖", "邹", "熊", "金", "陆", "郝", "孔", "白", "崔", "康",
	"毛", "邱", "秦", "江", "史", "顾", "侯", "邵", "孟", "龙",
	"万", "段", "雷", "钱", "汤", "尹", "黎", "易", "常", "武",
	"乔", "贺", "赖", "龚", "文", "施", "陶", "严", "华", "韦",
}

var cnGivenMale2 = []string{
	"浩然", "子轩", "宇航", "思远", "明哲", "嘉诚", "俊杰", "文博", "晨曦", "清扬",
	"子墨", "致远", "泽宇", "俊豪", "志强", "建华", "伟明", "晓峰", "沐辰", "亦辰",
	"星辰", "锦程", "浩宇", "宇泽", "柏然", "知行", "云深", "青川", "远舟", "明轩",
	"天宇", "博文", "景轩", "旭尧", "鸿涛", "伟祺", "荣轩", "越泽", "浩南", "瑾瑜",
	"皓轩", "志泽", "子骞", "睿渊", "弘文", "哲瀚", "雨泽", "楷瑞", "建辉", "晋鹏",
	"天磊", "绍辉", "泽洋", "鑫磊", "昊强", "伟宸", "博超", "君浩", "子默", "鹏涛",
	"鹤轩", "越彬", "靖琪", "明辉", "伟诚", "健柏", "修杰", "峻熙", "嘉懿", "煜城",
	"烨伟", "苑博", "伟泽", "鸿煊", "博涛", "烨霖", "烨华", "智宸", "正豪", "昊然",
	"明杰", "立诚", "立轩", "立辉", "鑫鹏", "俊驰", "晟睿", "天佑", "文昊", "修洁",
	"远航", "俊楠", "嘉熙", "振宇", "家豪", "宇轩", "一帆", "文涛", "国栋", "志明",
	"海涛", "建军", "永强", "明华", "超群", "启明", "正阳", "俊峰", "凯文", "志远",
	"宇辰", "昊天", "景明", "彦博", "嘉豪", "梓轩", "晨阳", "逸飞", "承泽", "泽楷",
	"明远", "怀瑾", "景行", "安澜", "星野", "云帆", "长风", "书航", "乐康", "鸿宇",
}

var cnGivenFemale2 = []string{
	"梓涵", "欣怡", "若曦", "一诺", "雨桐", "诗涵", "文静", "丽娜", "佳琪", "心怡",
	"语嫣", "梦琪", "艺涵", "书瑶", "清欢", "安然", "苏暖", "念安", "云舒", "静好",
	"晚晴", "思琪", "梦瑶", "可馨", "漫妮", "月婵", "静香", "梦洁", "凌薇", "雅静",
	"雪丽", "依娜", "雅芙", "雨婷", "怡香", "珺瑶", "婉婷", "睿婕", "雅琳", "静琪",
	"彦妮", "馨蕊", "静宸", "雪慧", "淑颖", "乐姗", "玥怡", "芸熙", "钰彤", "璟雯",
	"天瑜", "婧琪", "诗琪", "美萱", "煜婷", "笑怡", "优璇", "雨嘉", "娅楠", "思涵",
	"语桐", "晨希", "沐瑶", "若宁", "知夏", "浅夏", "初雪", "语汐", "锦书", "南栀",
	"知意", "清晏", "婉清", "舒窈", "知微", "若溪", "念初", "听雨", "晴岚", "云起",
	"清浅", "知秋", "青禾", "沐晴", "安宁", "佳宁", "思语", "心语", "嘉欣", "晓雪",
	"晓丽", "晓敏", "晓燕", "晓红", "晓霞", "晓梅", "晓萍", "晓芳", "晓静", "晓婷",
	"晓晴", "晓月", "晓琳", "晓玲", "晓薇", "晓琪", "晓雅", "晓蕾", "晓菲", "晓萌",
	"晓璐", "晓慧", "晓莉", "诗雅", "佳怡", "语晨", "子衿", "可欣", "雅楠", "沐颜",
	"瑾萱", "语柔", "婉仪", "思瑶", "欣妍", "书宁", "清妍", "念慈", "宛如", "静姝",
}

var cnGivenSingle = []string{
	"宇", "浩", "轩", "博", "杰", "涛", "峰", "伟", "强", "明",
	"亮", "磊", "勇", "军", "刚", "平", "辉", "鹏", "飞", "超",
	"龙", "阳", "凯", "鑫", "斌", "俊", "哲", "文", "华", "健",
	"东", "南", "安", "宁", "康", "乐", "晨", "曦", "林", "森",
	"川", "海", "江", "泽", "润", "清", "风", "云", "雪", "雨",
	"晴", "月", "星", "辰", "光", "远", "航", "帆", "舟", "青",
	"松", "柏", "竹", "梅", "兰", "莲", "荷", "萍", "芳", "芬",
	"红", "霞", "丽", "娜", "敏", "静", "雅", "婷", "琳", "玲",
	"燕", "薇", "琪", "瑶", "涵", "怡", "欣", "悦", "暖", "萌",
	"柔", "婉", "舒", "萱", "芸", "汐", "桐", "诺", "语", "诗",
	"梦", "初", "念", "夏", "秋", "然", "瑾", "瑜", "墨", "白",
}

var cnFriendlyA = []string{
	"鱼", "杜", "林", "哲", "凯", "杰", "峰", "明", "浩", "泽",
	"轩", "远", "墨", "南", "北", "清", "安", "阳", "晨", "辉",
	"文", "博", "乐", "宁", "川", "山", "海", "云", "风", "星",
	"月", "暖", "晴", "夏", "秋", "雪", "茶", "白", "飞", "超",
	"豪", "宇", "辰", "松", "竹", "枫", "舟", "禾", "溪", "然",
}

var cnFriendlyXiao = []string{
	"陈", "林", "张", "李", "王", "刘", "周", "吴", "赵", "孙",
	"胡", "高", "何", "郭", "马", "梁", "宋", "郑", "谢", "韩",
	"唐", "许", "沈", "苏", "卢", "蔡", "叶", "余", "杜", "夏",
	"江", "顾", "孟", "秦", "白", "鱼", "鹿", "熊", "猫", "橘",
	"桃", "柚", "汐", "满", "雪", "雨", "晴", "暖", "安", "乐",
	"星", "月", "舟", "禾", "川", "溪", "枫", "竹", "桐", "颜",
	"沫", "冉", "悠", "柒", "九", "七", "麦", "米", "糖", "梨",
}

var cnFriendlyLao = []string{
	"陈", "林", "张", "李", "王", "刘", "周", "吴", "赵", "高",
	"何", "马", "宋", "郑", "唐", "许", "沈", "苏", "叶", "杜",
	"夏", "江", "顾", "秦", "白", "胡", "朱", "郭", "罗", "梁",
	"谢", "韩", "冯", "程", "曹", "袁", "邓", "彭", "吕", "蒋",
}

var cnCuratedNicknames = []string{
	"清风徐来", "山海皆可平", "听风看海", "半夏微凉", "南风知意", "云卷云舒", "星河滚烫", "浅夏拾光",
	"晚风轻拂", "白茶清欢", "岁岁安澜", "一叶知秋", "林间清风", "月色真美", "人间烟火", "青禾微雨",
	"向阳而生", "慢煮光阴", "浮生若梦", "江畔晚风", "山河远阔", "满船清梦", "落日余晖", "海盐芝士",
	"热拿铁", "白桃乌龙", "青提茉莉", "杨枝甘露", "橘子汽水", "抹茶拿铁", "焦糖布丁", "草莓麻薯",
	"海风微咸", "晴空万里", "微风不燥", "阳光正好", "星辰大海", "山川湖海", "人间值得", "顺遂无虞",
	"平安喜乐", "万事胜意", "未来可期", "前程似锦", "自由如风", "从容不迫", "心怀暖阳", "步履不停",
	"静待花开", "知足常乐", "温柔晚风", "夏日限定", "秋日私语", "冬日暖阳", "春日来信", "晨光微露",
	"暮色四合", "星夜兼程", "踏浪而行", "追风少年", "自在清风", "南枝向暖", "北岸初晴", "西窗听雨",
	"东篱采菊", "长安故人", "江南烟雨", "西湖月色", "姑苏清风", "锦城花开", "山城晚风", "海滨日出",
	"云端漫步", "时光旅人", "青衫故人", "清欢渡", "山野居", "听雨轩", "望月楼", "醉清风",
	"笑春风", "扶摇直上", "乘风破浪", "海阔天空", "云淡风轻", "风轻云淡", "宁静致远", "海纳百川",
	"初心不改", "砥砺前行", "笃行致远", "行稳致远", "静水流深", "温润如玉", "君子如风", "素履以往",
	"锦瑟华年", "流年似水", "岁月静好", "现世安稳", "长安常安", "喜乐安宁", "拾光者", "逐光者",
	"白日梦想家", "橘子海", "微光倾城", "暮光之城", "山间明月", "江上清风", "竹影清风", "松间明月",
	"清泉石上流", "烟雨江南", "落花时节", "青梅煮酒", "绿蚁新醅", "红泥小炉", "煮茶听雨", "临窗听雪",
	"看山是山", "一苇以航", "沧海一粟", "清风明月", "朗月清风", "春和景明", "秋高气爽", "风和日丽",
	"鸟语花香", "云开雾散", "雨过天晴", "柳暗花明", "水落石出", "风生水起", "步步高升", "蒸蒸日上",
	"欣欣向荣", "日新月异", "生机勃勃", "春意盎然", "桃李满园", "金玉满堂", "福星高照", "吉星高照",
	"心想事成", "梦想成真", "好事连连", "好运常伴", "笑口常开", "青春常驻", "活力满满", "元气满满",
	"开心果", "小太阳", "向日葵", "满天星", "薰衣草", "风信子", "薄荷糖", "牛奶糖",
	"蜜桃茶", "柚子茶", "柠檬水", "生椰拿铁", "桂花乌龙", "茉莉奶绿", "芋泥波波", "芝士莓莓",
	"烤布蕾", "提拉米苏", "舒芙蕾", "牛角包", "菠萝包", "蛋挞王子", "糯米团子", "红豆沙",
	"青团子", "汤圆圆", "小笼包", "生煎包", "热干面", "牛肉面", "螺蛳粉", "冰粉粉",
	"清补凉", "双皮奶", "姜撞奶", "芒果班戟", "榴莲千层", "芝士蛋糕", "海盐卷", "肉松小贝",
	"云朵棉花糖", "草莓冰沙", "西瓜气泡", "蓝莓酸奶", "蜂蜜柚子", "红茶玛奇朵", "燕麦拿铁", "冷萃咖啡",
	"北纬三十度", "东经一百二", "三餐四季", "朝暮与年岁", "清风入怀", "明月入梦", "晚霞温柔", "星光漫漫",
	"长夜有光", "山高水长", "水木清华", "桃之夭夭", "灼灼其华", "蒹葭苍苍", "白露为霜", "青青子衿",
	"悠悠我心", "沧浪之水", "渔舟唱晚", "雁字回时", "月满西楼", "疏影横斜", "暗香浮动", "春风得意",
	"快意人生", "潇洒走一回", "悠然自得", "闲云野鹤", "归去来兮", "世外桃源", "曲径通幽", "竹林深处",
}

var cnNickPrefixes = []string{
	"清风", "晚风", "南风", "晨曦", "微风", "晴空", "山海", "星河", "云端", "初夏",
	"浅夏", "半夏", "深秋", "初雪", "白茶", "青柠", "橘子", "蜜桃", "海盐", "薄荷",
	"沐风", "听雨", "望月", "踏雪", "寻梦", "拾光", "暖阳", "落日", "江枫", "青禾",
	"南枝", "北辰", "溪畔", "林深", "云深", "竹影", "花间", "茶语", "时光", "岁月",
	"山野", "远舟", "微光", "星野", "流年", "浅墨", "清舟", "安澜", "知夏", "知秋",
	"初见", "如风", "自在", "向阳", "温柔", "海风", "松风", "明月", "暮色", "星夜",
	"晴川", "青衫", "素心", "锦书", "兰亭", "杏雨", "桂花", "茉莉", "生椰", "抹茶",
}

var cnNickSuffixes = []string{
	"微凉", "拾光", "知意", "清欢", "漫步", "如梦", "初晴", "听雨", "看海", "轻语",
	"安然", "常安", "喜乐", "顺遂", "可期", "同行", "远行", "归来", "小筑", "日记",
	"笔记", "茶馆", "先生", "姑娘", "同学", "少年", "旅人", "行者", "清风", "明月",
	"微雨", "晚霞", "日出", "星辰", "大海", "山川", "烟火", "暖阳", "时光", "清茶",
	"汽水", "拿铁", "乌龙", "布丁", "物语", "来信", "私语", "故人", "入怀", "倾城",
	"徐来", "不燥", "正好", "可平", "远阔", "深处", "岸边", "渡口", "小站", "微甜",
}

// GenerateChineseNicks generates count unique, authentic Chinese names and/or WeChat-style nicknames,
// guaranteed to avoid every entry in exclude (case-trimmed exact match).
// Supported styles: "mixed" (default: real names + chat nicknames), "realname", "nickname".
func GenerateChineseNicks(count int, style string, exclude map[string]struct{}) []string {
	if count <= 0 {
		count = DefaultNickCollectCount
	}
	if count > MaxNickCollectCount {
		count = MaxNickCollectCount
	}
	style = strings.ToLower(strings.TrimSpace(style))
	if style != "realname" && style != "nickname" {
		style = "mixed"
	}

	seen := make(map[string]struct{}, len(exclude)+count)
	for k := range exclude {
		if t := strings.TrimSpace(k); t != "" {
			seen[t] = struct{}{}
		}
	}

	out := make([]string, 0, count)
	addIfNew := func(s string) bool {
		s = strings.TrimSpace(s)
		if s == "" {
			return false
		}
		if _, exists := seen[s]; exists {
			return false
		}
		seen[s] = struct{}{}
		out = append(out, s)
		return true
	}

	pickRealName := func() string {
		sur := cnSurnames[rand.Intn(len(cnSurnames))]
		r := rand.Intn(100)
		switch {
		case r < 38:
			return sur + cnGivenMale2[rand.Intn(len(cnGivenMale2))]
		case r < 76:
			return sur + cnGivenFemale2[rand.Intn(len(cnGivenFemale2))]
		default:
			g := cnGivenSingle[rand.Intn(len(cnGivenSingle))]
			if g == sur {
				g = cnGivenSingle[(rand.Intn(len(cnGivenSingle)-1)+1)%len(cnGivenSingle)]
			}
			return sur + g
		}
	}

	pickFriendlyNick := func() string {
		switch rand.Intn(10) {
		case 0, 1, 2, 3:
			return "阿" + cnFriendlyA[rand.Intn(len(cnFriendlyA))]
		case 4, 5, 6, 7, 8:
			return "小" + cnFriendlyXiao[rand.Intn(len(cnFriendlyXiao))]
		default:
			return "老" + cnFriendlyLao[rand.Intn(len(cnFriendlyLao))]
		}
	}

	// Shuffle curated nicknames once for variety
	curatedIdx := rand.Perm(len(cnCuratedNicknames))
	curatedPos := 0
	pickCuratedOrComposedNick := func() string {
		if curatedPos < len(curatedIdx) && rand.Intn(100) < 42 {
			v := cnCuratedNicknames[curatedIdx[curatedPos]]
			curatedPos++
			return v
		}
		p := cnNickPrefixes[rand.Intn(len(cnNickPrefixes))]
		s := cnNickSuffixes[rand.Intn(len(cnNickSuffixes))]
		if p == s {
			return p + "星河"
		}
		return p + s
	}

	maxAttempts := count * 30
	if maxAttempts < 2000 {
		maxAttempts = 2000
	}
	for attempts := 0; len(out) < count && attempts < maxAttempts; attempts++ {
		var cand string
		switch style {
		case "realname":
			cand = pickRealName()
		case "nickname":
			if rand.Intn(100) < 28 {
				cand = pickFriendlyNick()
			} else {
				cand = pickCuratedOrComposedNick()
			}
		default: // mixed: 45% authentic real names + 20% friendly chat names + 35% natural nicknames
			roll := rand.Intn(100)
			switch {
			case roll < 45:
				cand = pickRealName()
			case roll < 65:
				cand = pickFriendlyNick()
			default:
				cand = pickCuratedOrComposedNick()
			}
		}
		addIfNew(cand)
	}

	// Deterministic fallback sweep if random probing didn't finish (e.g. huge count)
	if len(out) < count {
		for _, sur := range cnSurnames {
			for _, g := range cnGivenMale2 {
				if addIfNew(sur + g) && len(out) >= count {
					break
				}
			}
			if len(out) >= count {
				break
			}
		}
	}

	rand.Shuffle(len(out), func(i, j int) {
		out[i], out[j] = out[j], out[i]
	})
	return out
}

// DedupeNickList removes empty entries and duplicates while preserving original order.
func DedupeNickList(list []string) []string {
	seen := make(map[string]struct{}, len(list))
	out := make([]string, 0, len(list))
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// DedupeNickPools ensures neither referrer nor newbie has internal duplicates,
// and removes any name from newbie that already exists in referrer so the two pools never overlap.
func DedupeNickPools(referrer, newbie []string) (cleanRef, cleanNewbie []string, crossRemoved int) {
	cleanRef = DedupeNickList(referrer)
	refSet := make(map[string]struct{}, len(cleanRef))
	for _, r := range cleanRef {
		refSet[r] = struct{}{}
	}
	seenNew := make(map[string]struct{}, len(newbie))
	cleanNewbie = make([]string, 0, len(newbie))
	for _, n := range newbie {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if _, inRef := refSet[n]; inRef {
			crossRemoved++
			continue
		}
		if _, dup := seenNew[n]; dup {
			continue
		}
		seenNew[n] = struct{}{}
		cleanNewbie = append(cleanNewbie, n)
	}
	return cleanRef, cleanNewbie, crossRemoved
}

// FormatNickPool formats a nickname slice as one-per-line text for textarea storage.
func FormatNickPool(nicks []string) string {
	return strings.Join(nicks, "\n")
}
