package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// builtin_profiles.go — 平台内置上游模板（project 0，只读）。
//
// 为什么放服务端：内置模板原来只在前端硬编码，仅 OpenCloudOS 四条，API 消费方
// （manage 控制台、后续 CVE 修复面）拿不到。改为启动种子写入后，任何项目
// 列表都能读到全发行版内置模板，前端数组只作离线兜底。
//
// 版本/架构语义：
//   - URL 模板用 {version}/{architecture} 占位；supported_versions 为空表示不限版本；
//   - rpm 模板架构用 x86_64/aarch64/noarch；deb 模板走 dists 目录、URL 与架构无关，
//     引擎侧（fetchDEBPackages→debArch）会做 x86_64→amd64 映射；
//   - deb 模板 channel 留空：apt 的组件（main/universe…）由 Release 的 Components
//     字段决定，引擎会整组同步，前端按「channel 为空跳过展示」处理。

// builtinProfileDef 内置模板定义（种子数据源）。
type builtinProfileDef struct {
	Name                   string
	SystemProduct          string
	Channel                string
	URLTemplate            string
	PackageFormat          string
	SupportedVersions      []string
	SupportedArchitectures []string
	Description            string
}

var allArchs = []string{"x86_64", "aarch64", "noarch"}
var rpmArchs = []string{"x86_64", "aarch64"}
var debArchs = []string{"x86_64", "aarch64"}

var builtinUpstreamProfiles = []builtinProfileDef{
	// ---- CentOS Stream / Rocky / AlmaLinux / EPEL（rpm 系同构，dnf 可直接消费）----
	{Name: "CentOS Stream BaseOS", SystemProduct: "CentOS Stream", Channel: "BaseOS",
		URLTemplate:       "https://stream.centos.org/{version}-stream/BaseOS/{architecture}/os/",
		PackageFormat:     model.PackageFormatRPM,
		SupportedVersions: []string{"9", "10"}, SupportedArchitectures: rpmArchs,
		Description: "CentOS Stream 基础系统官方源，版本填主版本号（9/10）"},
	{Name: "CentOS Stream AppStream", SystemProduct: "CentOS Stream", Channel: "AppStream",
		URLTemplate:       "https://stream.centos.org/{version}-stream/AppStream/{architecture}/os/",
		PackageFormat:     model.PackageFormatRPM,
		SupportedVersions: []string{"9", "10"}, SupportedArchitectures: rpmArchs,
		Description: "CentOS Stream 应用组件官方源"},
	{Name: "Rocky Linux BaseOS", SystemProduct: "Rocky Linux", Channel: "BaseOS",
		URLTemplate:       "https://dl.rockylinux.org/pub/rocky/{version}/BaseOS/{architecture}/os/",
		PackageFormat:     model.PackageFormatRPM,
		SupportedVersions: []string{"8", "9", "10"}, SupportedArchitectures: rpmArchs,
		Description: "Rocky Linux 基础系统官方源（CVE 公告流与 RHEL 同源）"},
	{Name: "Rocky Linux AppStream", SystemProduct: "Rocky Linux", Channel: "AppStream",
		URLTemplate:       "https://dl.rockylinux.org/pub/rocky/{version}/AppStream/{architecture}/os/",
		PackageFormat:     model.PackageFormatRPM,
		SupportedVersions: []string{"8", "9", "10"}, SupportedArchitectures: rpmArchs,
		Description: "Rocky Linux 应用组件官方源"},
	{Name: "Rocky Linux BaseOS 国内镜像", SystemProduct: "Rocky Linux", Channel: "BaseOS",
		URLTemplate:       "https://mirrors.tuna.tsinghua.edu.cn/rocky/{version}/BaseOS/{architecture}/os/",
		PackageFormat:     model.PackageFormatRPM,
		SupportedVersions: []string{"8", "9", "10"}, SupportedArchitectures: rpmArchs,
		Description: "Rocky Linux 基础系统清华镜像源"},
	{Name: "AlmaLinux BaseOS", SystemProduct: "AlmaLinux", Channel: "BaseOS",
		URLTemplate:       "https://repo.almalinux.org/almalinux/{version}/BaseOS/{architecture}/os/",
		PackageFormat:     model.PackageFormatRPM,
		SupportedVersions: []string{"8", "9", "10"}, SupportedArchitectures: rpmArchs,
		Description: "AlmaLinux 基础系统官方源"},
	{Name: "AlmaLinux AppStream", SystemProduct: "AlmaLinux", Channel: "AppStream",
		URLTemplate:       "https://repo.almalinux.org/almalinux/{version}/AppStream/{architecture}/os/",
		PackageFormat:     model.PackageFormatRPM,
		SupportedVersions: []string{"8", "9", "10"}, SupportedArchitectures: rpmArchs,
		Description: "AlmaLinux 应用组件官方源"},
	{Name: "EPEL", SystemProduct: "EPEL", Channel: "EPEL",
		URLTemplate:       "https://dl.fedoraproject.org/pub/epel/{version}/Everything/{architecture}/",
		PackageFormat:     model.PackageFormatRPM,
		SupportedVersions: []string{"8", "9", "10"}, SupportedArchitectures: rpmArchs,
		Description: "EPEL 社区附加包源，版本与 RHEL 系主版本对应"},
	{Name: "银河麒麟 V10 基础源", SystemProduct: "Kylin", Channel: "BaseOS",
		URLTemplate:       "https://update.cs2c.com.cn/NS/V10/{version}/os/adv/lic/base/{architecture}/",
		PackageFormat:     model.PackageFormatRPM,
		SupportedVersions: []string{"V10SP3"}, SupportedArchitectures: rpmArchs,
		Description: "银河麒麟高级服务器版 V10 官方源，版本填 SP 号（如 V10SP3）"},

	{Name: "OpenCloudOS BaseOS", SystemProduct: "OpenCloudOS", Channel: "BaseOS",
		URLTemplate:   "https://mirrors.opencloudos.org/opencloudos/{version}/BaseOS/{architecture}/os/",
		PackageFormat: model.PackageFormatRPM, SupportedVersions: []string{"9", "9.6"}, SupportedArchitectures: allArchs,
		Description: "OpenCloudOS 基础系统软件包官方源"},
	{Name: "OpenCloudOS AppStream", SystemProduct: "OpenCloudOS", Channel: "AppStream",
		URLTemplate:   "https://mirrors.opencloudos.org/opencloudos/{version}/AppStream/{architecture}/os/",
		PackageFormat: model.PackageFormatRPM, SupportedVersions: []string{"9", "9.6"}, SupportedArchitectures: allArchs,
		Description: "OpenCloudOS 应用与运行时组件官方源"},
	{Name: "OpenCloudOS BaseOS 国内镜像", SystemProduct: "OpenCloudOS", Channel: "BaseOS",
		URLTemplate:   "https://mirrors.opencloudos.tech/opencloudos/{version}/BaseOS/{architecture}/os/",
		PackageFormat: model.PackageFormatRPM, SupportedVersions: []string{"9", "9.6"}, SupportedArchitectures: allArchs,
		Description: "OpenCloudOS 基础系统软件包国内镜像源，与官方源同构"},
	{Name: "OpenCloudOS AppStream 国内镜像", SystemProduct: "OpenCloudOS", Channel: "AppStream",
		URLTemplate:   "https://mirrors.opencloudos.tech/opencloudos/{version}/AppStream/{architecture}/os/",
		PackageFormat: model.PackageFormatRPM, SupportedVersions: []string{"9", "9.6"}, SupportedArchitectures: allArchs,
		Description: "OpenCloudOS 应用与运行时组件国内镜像源，与官方源同构"},

	// ---- OpenCloudOS（rpm 系同构；目录按通用目录呈现，不做缺省发行版假设）----
	// ---- Ubuntu / Debian（deb 系：dists 目录模板，version 填套件代号）----
	{Name: "Ubuntu 官方主源", SystemProduct: "Ubuntu", Channel: "",
		URLTemplate:   "https://archive.ubuntu.com/ubuntu/dists/{version}/",
		PackageFormat: model.PackageFormatDEB, SupportedVersions: []string{"jammy", "noble", "questing", "resolute"}, SupportedArchitectures: debArchs,
		Description: "Ubuntu 官方源，版本填套件代号（如 noble、jammy），同步 Release 全部组件"},
	{Name: "Ubuntu 清华镜像", SystemProduct: "Ubuntu", Channel: "",
		URLTemplate:   "https://mirrors.tuna.tsinghua.edu.cn/ubuntu/dists/{version}/",
		PackageFormat: model.PackageFormatDEB, SupportedVersions: []string{"jammy", "noble", "questing", "resolute"}, SupportedArchitectures: debArchs,
		Description: "Ubuntu 清华镜像源，版本填套件代号（如 noble、jammy）"},
	{Name: "Debian 官方源", SystemProduct: "Debian", Channel: "",
		URLTemplate:       "https://deb.debian.org/debian/dists/{version}/",
		PackageFormat:     model.PackageFormatDEB,
		SupportedVersions: []string{"bookworm", "trixie"}, SupportedArchitectures: debArchs,
		Description: "Debian 官方源（12 bookworm / 13 trixie），同步 Release 全部组件"},
	{Name: "Debian 清华镜像", SystemProduct: "Debian", Channel: "",
		URLTemplate:       "https://mirrors.tuna.tsinghua.edu.cn/debian/dists/{version}/",
		PackageFormat:     model.PackageFormatDEB,
		SupportedVersions: []string{"bookworm", "trixie"}, SupportedArchitectures: debArchs,
		Description: "Debian 清华镜像源（12 bookworm / 13 trixie）"},
}

// SeedBuiltinUpstreamProfiles 启动时把内置上游模板写入 project 0；按名称幂等，已存在则跳过。
// 返回本次新建条数。
func SeedBuiltinUpstreamProfiles(ctx context.Context) (int, error) {
	repo := dao.NewUpstreamProfileRepository()
	created := 0
	for _, def := range builtinUpstreamProfiles {
		existing, err := repo.FindByProjectAndName(ctx, 0, def.Name)
		if err == nil {
			// 模板升级传播：内置条目已存在但版本清单/描述与内置定义不一致时更新
			// （否则旧部署永远拿不到新补充的 SupportedVersions，级联选择空转）。
			wantVersions := marshalJSONStrings(def.SupportedVersions)
			if existing.SupportedVersions != wantVersions || existing.Description != def.Description {
				if err := repo.Update(ctx, existing.ID, map[string]any{
					"supported_versions": wantVersions,
					"description":        def.Description,
					"url_template":       def.URLTemplate,
					"updated_at":         time.Now().UTC(),
				}); err != nil {
					return created, err
				}
			}
			continue
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return created, err
		}
		row := &model.RepositoryUpstreamProfile{
			ProjectID: 0, Name: def.Name, SystemProduct: def.SystemProduct,
			Channel: def.Channel, URLTemplate: def.URLTemplate,
			PackageFormat:          def.PackageFormat,
			SupportedVersions:      marshalJSONStrings(def.SupportedVersions),
			SupportedArchitectures: marshalJSONStrings(def.SupportedArchitectures),
			Description:            def.Description, Builtin: true, Enabled: true,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := repo.Create(ctx, row); err != nil {
			return created, err
		}
		created++
	}
	return created, nil
}

// marshalJSONStrings 序列化字符串数组；nil 归一为空数组（语义：不限制），避免落成 null。
func marshalJSONStrings(values []string) string {
	if values == nil {
		values = []string{}
	}
	raw, _ := json.Marshal(values)
	return string(raw)
}
