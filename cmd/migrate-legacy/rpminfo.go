package main

import (
	"fmt"
	rpmmeta "github.com/cavaliergopher/rpm"
	"os"
	"strings"
)

// writeLegacyRPMMetadataFromFile 优先从 RPM 包头提取 provides/requires/license 等完整元数据；
// 失败时回退到最小 XML（旧包损坏或不是 RPM）。
func writeLegacyRPMMetadataFromFile(metaPath string, pkg legacyPackage, location, checksum string,
	size int64, payloadPath string,
) error {
	info, err := rpmmeta.Open(payloadPath)
	if err != nil {
		return writeLegacyRPMMetadata(metaPath, pkg, location, checksum, size)
	}
	var builder strings.Builder
	builder.WriteString("<package type=\"rpm\">\n")
	fmt.Fprintf(&builder, "  <name>%s</name>\n", escapeLegacyXML(firstNonEmpty(info.Name(), pkg.Name)))
	fmt.Fprintf(&builder, "  <arch>%s</arch>\n", escapeLegacyXML(firstNonEmpty(info.Architecture(), pkg.Arch)))
	epoch := info.Epoch()
	if epoch == 0 {
		epoch = parseEpochValue(pkg.Epoch)
	}
	fmt.Fprintf(&builder, "  <version epoch=\"%d\" ver=\"%s\" rel=\"%s\"/>\n",
		epoch, escapeLegacyXML(firstNonEmpty(info.Version(), pkg.Version)),
		escapeLegacyXML(firstNonEmpty(info.Release(), pkg.Release)))
	fmt.Fprintf(&builder, "  <checksum type=\"sha256\" pkgid=\"YES\">%s</checksum>\n",
		escapeLegacyXML(checksum))
	fmt.Fprintf(&builder, "  <summary>%s</summary>\n",
		escapeLegacyXML(firstNonEmpty(info.Summary(), pkg.FileName)))
	fmt.Fprintf(&builder, "  <description>%s</description>\n",
		escapeLegacyXML(firstNonEmpty(info.Description(), info.Summary(), pkg.FileName)))
	fmt.Fprintf(&builder, "  <packager>%s</packager>\n", escapeLegacyXML(info.Packager()))
	fmt.Fprintf(&builder, "  <url>%s</url>\n", escapeLegacyXML(info.URL()))
	buildTime := info.BuildTime().Unix()
	if info.BuildTime().IsZero() {
		buildTime = 0
	}
	fmt.Fprintf(&builder, "  <time file=\"0\" build=\"%d\"/>\n", buildTime)
	fmt.Fprintf(&builder, "  <size package=\"%d\" installed=\"%d\" archive=\"%d\"/>\n",
		size, info.Size(), info.ArchiveSize())
	fmt.Fprintf(&builder, "  <location href=\"packages/%s\"/>\n", escapeLegacyXML(location))
	builder.WriteString("  <format>\n")
	fmt.Fprintf(&builder, "    <rpm:license>%s</rpm:license>\n", escapeLegacyXML(info.License()))
	fmt.Fprintf(&builder, "    <rpm:vendor>%s</rpm:vendor>\n", escapeLegacyXML(info.Vendor()))
	groups := info.Groups()
	group := ""
	if len(groups) > 0 {
		group = groups[0]
	}
	fmt.Fprintf(&builder, "    <rpm:group>%s</rpm:group>\n", escapeLegacyXML(group))
	fmt.Fprintf(&builder, "    <rpm:buildhost>%s</rpm:buildhost>\n", escapeLegacyXML(info.BuildHost()))
	fmt.Fprintf(&builder, "    <rpm:sourcerpm>%s</rpm:sourcerpm>\n", escapeLegacyXML(info.SourceRPM()))
	start, end := info.HeaderRange()
	fmt.Fprintf(&builder, "    <rpm:header-range start=\"%d\" end=\"%d\"/>\n", start, end)
	appendDependencyGroup(&builder, "provides", info.Provides())
	appendDependencyGroup(&builder, "requires", info.Requires())
	appendDependencyGroup(&builder, "conflicts", info.Conflicts())
	appendDependencyGroup(&builder, "obsoletes", info.Obsoletes())
	builder.WriteString("  </format>\n</package>")
	if err := os.MkdirAll(filepathDir(metaPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(metaPath, []byte(builder.String()), 0o644)
}

func appendDependencyGroup(builder *strings.Builder, name string, dependencies []rpmmeta.Dependency) {
	if len(dependencies) == 0 {
		return
	}
	fmt.Fprintf(builder, "    <rpm:%s>\n", name)
	for _, dependency := range dependencies {
		if strings.TrimSpace(dependency.Name()) == "" {
			continue
		}
		fmt.Fprintf(builder, "      <rpm:entry name=\"%s\"", escapeLegacyXML(dependency.Name()))
		if flag := dependencyFlag(dependency.Flags()); flag != "" {
			fmt.Fprintf(builder, " flags=\"%s\"", flag)
		}
		if dependency.Epoch() != 0 {
			fmt.Fprintf(builder, " epoch=\"%d\"", dependency.Epoch())
		}
		if dependency.Version() != "" {
			fmt.Fprintf(builder, " ver=\"%s\"", escapeLegacyXML(dependency.Version()))
		}
		if dependency.Release() != "" {
			fmt.Fprintf(builder, " rel=\"%s\"", escapeLegacyXML(dependency.Release()))
		}
		builder.WriteString("/>\n")
	}
	fmt.Fprintf(builder, "    </rpm:%s>\n", name)
}

func dependencyFlag(flags int) string {
	switch flags & (rpmmeta.DepFlagEqual | rpmmeta.DepFlagLesser | rpmmeta.DepFlagGreater) {
	case rpmmeta.DepFlagEqual:
		return "EQ"
	case rpmmeta.DepFlagLesser:
		return "LT"
	case rpmmeta.DepFlagGreater:
		return "GT"
	case rpmmeta.DepFlagLesserOrEqual:
		return "LE"
	case rpmmeta.DepFlagGreaterOrEqual:
		return "GE"
	default:
		return ""
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func parseEpochValue(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	value := 0
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0
		}
		value = value*10 + int(r-'0')
	}
	return value
}

func filepathDir(path string) string {
	index := strings.LastIndex(path, string(os.PathSeparator))
	if index < 0 {
		return "."
	}
	return path[:index]
}
