package sdk

// 域名常量
const (
	PAN_DOMAIN     = "https://pan.quark.cn"      // 主要用于用户信息获取
	DRIVE_DOMAIN   = "https://drive-pc.quark.cn" // 主要用于大部分API请求
	DRIVE_H_DOMAIN = "https://drive-h.quark.cn"  // save_share_file部分请求
)

// 用户信息
const (
	USER_INFO   = "/account/info"
	MEMBER_INFO = "/1/clouddrive/member" // 会员与容量信息（返回 use_capacity / total_capacity）
)

// 文件上传
const (
	FILE_UPLOAD_PRE    = "/1/clouddrive/file/upload/pre"
	FILE_UPDATE_HASH   = "/1/clouddrive/file/update/hash"
	FILE_UPLOAD_AUTH   = "/1/clouddrive/file/upload/auth"
	FILE_UPLOAD_FINISH = "/1/clouddrive/file/upload/finish"
)

// 文件下载
const (
	FILE_DOWNLOAD = "/1/clouddrive/file/download"
	DRIVE_CONFIG  = "/1/clouddrive/config" // 用于重新下发 __puus 的轻量接口
)

// 桌面客户端身份标识。
//
// 夸克服务端按「请求方的客户端标识」决定下发哪条下载通道：网页浏览器 UA 拿到的是
// 网页端限速直链，只有携带桌面客户端 UA（quark-cloud-drive/...）时才会拿到客户端通道
// 的直链。本仓库 v1.6.0 之前把它当作 23018 的异常兜底，导致 SVIP 账号也一直在走限速通道。
// 现将其作为申请下载直链的默认身份；若日后夸克升级校验，只需改这两个常量。
const (
	quarkClientUA      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) quark-cloud-drive/2.5.56 Chrome/100.0.4896.160 Electron/18.3.5.12-a038f7b798 Safari/537.36 Channel/pckk_other_ch"
	quarkClientVersion = "2.5.56"
)

// 文件列表
const (
	FILE_SORT = "/1/clouddrive/file/sort"
)

// 文件操作
const (
	FILE_MOVE     = "/1/clouddrive/file/move"
	FILE_COPY     = "/1/clouddrive/file/copy"
	FILE_RENAME   = "/1/clouddrive/file/rename"
	FILE_DELETE   = "/1/clouddrive/file/delete"
	CREATE_FOLDER = "/1/clouddrive/file"
)

// 内容分享
const (
	SHARE               = "/1/clouddrive/share"
	SHARE_PASSWORD      = "/1/clouddrive/share/password"
	SHARE_DELETE        = "/1/clouddrive/share/delete"
	SHARE_MYPAGE_DETAIL = "/1/clouddrive/share/mypage/detail"
)

// 任务状态
const (
	TASK = "/1/clouddrive/task"
)

// 保存分享内容
const (
	SHARE_SHAREPAGE_TOKEN  = "/1/clouddrive/share/sharepage/token"
	SHARE_SHAREPAGE_DETAIL = "/1/clouddrive/share/sharepage/detail"
	SHARE_SHAREPAGE_SAVE   = "/1/clouddrive/share/sharepage/save"
)
