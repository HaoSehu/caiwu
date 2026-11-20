// Package validate 提供统一入参校验。
//
// 设计依据：
//   - docs/ENGINEERING.md §2「统一校验：validator + 自定义规则；错误信息映射为简体中文」
//   - docs/API-DESIGN.md §1.3（422 响应携带字段级 errors）
//
// 职责边界：只做「结构体 tag 校验 → errs.Error」的转换。
// 业务规则校验（如「余额不足」）不在这里，那是域层的事。
//
// 为什么统一在这里：
//
//	若每个 handler 自己 `if x == "" { return fmt.Errorf(...) }`，
//	错误文案、字段名格式、状态码会各写一套，前端无法统一映射。
package validate

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/go-playground/validator/v10"

	"caiwu/reconstruction/internal/platform/errs"
)

// v 是共享的 validator 实例。
//
// validator 的 `Validate.Struct` 是并发安全的（内部缓存已加锁），
// 因此进程内单例即可，无需每次 New。
var v = newValidator()

func newValidator() *validator.Validate {
	inst := validator.New(validator.WithRequiredStructEnabled())

	// 字段名用 json tag（前端拿到的是 snake_case），而不是 Go 字段名
	inst.RegisterTagNameFunc(func(fld reflect.StructField) string {
		name := strings.SplitN(fld.Tag.Get("json"), ",", 2)[0]
		if name == "" || name == "-" {
			return fld.Name
		}
		return name
	})

	// 注册自定义规则：金额（最小货币单位整数，必须 > 0）
	// 用 rule 名 `cents`，tag 写法 `validate:"cents"`。
	// 必须注册失败只会在初始化期 panic（属于编程错误，不是运行时输入错误）。
	if err := inst.RegisterValidation("cents", validateCents); err != nil {
		panic(fmt.Sprintf("validate: 注册 cents 规则失败: %v", err))
	}
	return inst
}

// validateCents 校验金额为正向最小单位整数。
//
// 决策表：金额一律整数最小单位，禁 float。这里只能拿到整数类型；
// 若字段被声明为 float/string，**必须拒绝**——否则「禁 float」的红线
// 会在类型层面被绕过。
//
// 用 Kind 比较而非 switch：switch 会触发 exhaustive 对 reflect.Kind 的全枚举要求，
// 而这里只需关心整数家族。
func validateCents(fl validator.FieldLevel) bool {
	f := fl.Field()
	k := f.Kind()
	signed := k == reflect.Int || k == reflect.Int8 || k == reflect.Int16 ||
		k == reflect.Int32 || k == reflect.Int64
	unsigned := k == reflect.Uint || k == reflect.Uint8 || k == reflect.Uint16 ||
		k == reflect.Uint32 || k == reflect.Uint64
	switch {
	case signed:
		return f.Int() > 0
	case unsigned:
		return f.Uint() > 0
	default:
		return false
	}
}

// Struct 校验结构体，失败时返回 *errs.Error（422 + 字段级 errors）。
//
// 返回 nil 表示通过。错误信息已映射为简体中文。
func Struct(s any) error {
	err := v.Struct(s)
	if err == nil {
		return nil
	}

	var ves validator.ValidationErrors
	if !errors.As(err, &ves) {
		// 非校验类错误（如传入非结构体）：属于调用方编程错误，
		// 但也不能把内部细节抛给客户端，统一按参数错误处理。
		return errs.New(errs.CodePLTValidationFailed, "参数格式不正确")
	}

	fields := make([]errs.FieldError, 0, len(ves))
	for _, fe := range ves {
		fields = append(fields, errs.FieldError{
			Field:   fe.Field(),
			Message: messageFor(fe),
		})
	}
	return errs.New(errs.CodePLTValidationFailed, "参数校验失败").WithFields(fields...)
}

// messageFor 把 validator 的 tag 映射为简体中文文案。
//
// 只覆盖本项目实际会用到的规则；新增规则时必须在此登记，
// 否则会落到 default 分支返回「格式不正确」（不泄露内部 tag 名）。
func messageFor(fe validator.FieldError) string {
	switch fe.Tag() {
	case "required":
		return "不能为空"
	case "email":
		return "邮箱格式不正确"
	case "url":
		return "URL 格式不正确"
	case "min":
		return fmt.Sprintf("不能小于 %s", fe.Param())
	case "max":
		return fmt.Sprintf("不能大于 %s", fe.Param())
	case "len":
		return fmt.Sprintf("长度必须为 %s", fe.Param())
	case "gte":
		return fmt.Sprintf("不能小于 %s", fe.Param())
	case "lte":
		return fmt.Sprintf("不能大于 %s", fe.Param())
	case "oneof":
		return fmt.Sprintf("必须是以下之一：%s", strings.ReplaceAll(fe.Param(), " ", " / "))
	case "cent":
		return "金额必须大于 0"
	case "cents":
		return "金额必须大于 0（单位：分）"
	case "e164":
		return "手机号格式不正确"
	case "uuid":
		return "ID 格式不正确"
	default:
		return "格式不正确"
	}
}
