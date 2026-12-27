package dxacceptance

import "time"

// Config 是验收插件的唯一类型化配置定义，通过 yaml + plugin 标签派生 ConfigSchema。
type Config struct {
	Greeting string        `yaml:"greeting" plugin:"default=hello;description=回复前缀"`
	Timeout  time.Duration `yaml:"timeout" plugin:"default=3s;description=可选操作超时"`
	Token    string        `yaml:"token" plugin:"secret;description=可选敏感 token 示例"`
}
