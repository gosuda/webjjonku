package portal

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
)

// Privacy-safe, human-memorable lowercase ASCII word lists for generating
// DNS-safe <adjective>-<noun> service labels without leaking any PII
// (profile name, username, hostname, or directory name) into DNS/SNI/CT logs.
var labelAdjectives = [...]string{
	"amber", "april", "arctic", "ashen", "autumn", "azure", "basil", "birch",
	"blue", "bold", "brave", "breezy", "bright", "brisk", "bronze", "calm",
	"cedar", "chalk", "cider", "citrus", "clean", "clear", "clever", "cloud",
	"cobalt", "cool", "copper", "coral", "crisp", "cyan", "dapper", "dawn",
	"deep", "deft", "delta", "dew", "dusk", "eager", "early", "east",
	"ember", "even", "faint", "fair", "fast", "fern", "firm", "fleet",
	"flint", "floral", "foggy", "fond", "forest", "fresh", "frost", "gentle",
	"gilded", "glad", "glass", "gleam", "golden", "good", "grand", "green",
	"harbor", "hazel", "hollow", "honey", "humble", "icy", "indigo", "iron",
	"ivory", "jade", "jasper", "jolly", "keen", "kind", "lapis", "laurel",
	"lemon", "light", "lilac", "linen", "lively", "lofty", "lucid", "lunar",
	"maple", "meadow", "mellow", "mild", "mint", "misty", "modern", "mossy",
	"muted", "neat", "nimble", "noble", "north", "oaken", "ochre", "olive",
	"opal", "orange", "orchid", "outer", "pale", "pastel", "pearl", "pebble",
	"pine", "placid", "plain", "plush", "polar", "polite", "prime", "pure",
	"quartz", "quick", "quiet", "rapid", "red", "reed", "regal", "river",
	"rosy", "ruby", "russet", "rustic", "sable", "sage", "sandy", "satin",
	"scarlet", "scenic", "serene", "shaded", "sharp", "sheer", "shining", "sienna",
	"silent", "silky", "silver", "simple", "sleek", "slim", "smart", "smooth",
	"snowy", "soft", "solar", "solid", "sonic", "south", "spare", "spark",
	"spring", "spruce", "stable", "starry", "steady", "steel", "still", "stone",
	"stout", "subtle", "summer", "sunny", "supple", "sure", "sweet", "swift",
	"tame", "teal", "tender", "tidal", "tidy", "timber", "topaz", "true",
	"tulip", "umber", "upbeat", "urban", "valid", "velvet", "verdant", "vivid",
	"warm", "west", "wheat", "white", "wide", "wild", "willow", "windy",
	"winter", "wise", "witty", "wooden", "woven", "yellow", "young", "zesty",
}

var labelNouns = [...]string{
	"acorn", "alder", "alpaca", "anchor", "anise", "anvil", "apple", "arbor",
	"arch", "aspen", "aster", "atlas", "badger", "bamboo", "barge", "barley",
	"basin", "beacon", "beaver", "beech", "berry", "bison", "bloom", "bobcat",
	"bough", "boulder", "brook", "brush", "cairn", "canary", "canyon", "cape",
	"caribou", "carnation", "cavern", "cedar", "chaff", "chalet", "clover", "coast",
	"comet", "condor", "coral", "cougar", "cove", "crane", "creek", "crest",
	"cricket", "crocus", "crown", "cypress", "dahlia", "daisy", "deer", "delta",
	"dingo", "dolphin", "dove", "drift", "dune", "eagle", "egret", "elder",
	"elk", "elm", "ermine", "falcon", "fawn", "fennel", "fern", "ferret",
	"field", "finch", "fir", "fjord", "flame", "flint", "flora", "flute",
	"foal", "forest", "forge", "fox", "frost", "garden", "garnet", "gazelle",
	"gecko", "geyser", "glade", "glacier", "glen", "gopher", "gorse", "granite",
	"grove", "gull", "harbor", "hare", "hawk", "hazel", "heath", "hemlock",
	"heron", "hill", "holly", "hornet", "ibex", "ibis", "iguana", "inlet",
	"iris", "island", "ivy", "jackal", "jaguar", "jay", "juniper", "kayak",
	"kelp", "kestrel", "kettle", "kiwi", "knoll", "koala", "lagoon", "lake",
	"larch", "lark", "laurel", "leaf", "ledge", "lemur", "lichen", "lilac",
	"lily", "linden", "linnet", "llama", "loch", "lodge", "lotus", "lynx",
	"magpie", "mallow", "mango", "maple", "marble", "marsh", "marten", "meadow",
	"mesa", "minnow", "mist", "monarch", "moose", "moss", "moth", "myrtle",
	"narwhal", "nectar", "nettle", "newt", "nutmeg", "oak", "oasis", "ocelot",
	"olive", "onyx", "opal", "orbit", "orchid", "oriole", "osprey", "otter",
	"owl", "panda", "pansy", "parrot", "path", "peach", "peak", "pear",
	"pebble", "pelican", "peony", "pepper", "perch", "petal", "petrel", "phlox",
	"pika", "pine", "pipit", "plain", "plover", "plum", "pond", "poplar",
	"poppy", "prairie", "prism", "puffin", "puma", "quail", "quartz", "quince",
	"rabbit", "rain", "raven", "reef", "ridge", "river", "robin", "rowan",
	"saffron", "sage", "salmon", "sand", "seal", "sedge", "sequoia", "shale",
	"shell", "shore", "shrike", "sky", "slate", "sloth", "snow", "sorrel",
	"sparrow", "spire", "spring", "spruce", "star", "stoat", "stone", "stork",
	"stream", "summit", "sun", "swan", "swift", "sycamore", "tansy", "tapir",
	"teal", "tern", "thistle", "thrush", "thyme", "tide", "tiger", "timber",
	"topaz", "toucan", "trail", "trout", "tulip", "tundra", "turtle", "vale",
	"valley", "verbena", "violet", "viper", "vole", "walnut", "walrus", "warbler",
	"wave", "weasel", "whale", "wheat", "willow", "wind", "wombat", "wren",
	"yarrow", "yew", "zebra", "zephyr", "zinnia",
}

// GenerateRandomLabel creates a cryptographically random lowercase DNS-safe
// "<adjective>-<noun>" label, retrying if it collides with avoid.
func GenerateRandomLabel(avoid map[string]bool) (string, error) {
	for range 32 {
		adjIdx, err := cryptoRandInt(len(labelAdjectives))
		if err != nil {
			return "", fmt.Errorf("generate label adjective: %w", err)
		}
		nounIdx, err := cryptoRandInt(len(labelNouns))
		if err != nil {
			return "", fmt.Errorf("generate label noun: %w", err)
		}
		label := labelAdjectives[adjIdx] + "-" + labelNouns[nounIdx]
		if !avoid[label] {
			return label, nil
		}
	}
	return "", fmt.Errorf("failed to generate unique random service label")
}

func cryptoRandInt(n int) (int, error) {
	if n <= 0 {
		return 0, fmt.Errorf("invalid bound %d", n)
	}
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0, err
	}
	return int(binary.BigEndian.Uint32(buf[:]) % uint32(n)), nil
}
