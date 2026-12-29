// Package users は、1つの定義から internal・partner・public の API を作る例。
package users

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/imohiyoko/API/define"
	"github.com/imohiyoko/API/port"
)

// User はユーザー。email は partner 以上、note は internal で、権限 users.notes:read のある主体にだけ見せる。
type User struct {
	ID    string `api:"id"`
	Name  string `api:"name"`
	Email string `api:"email,min=partner"`
	Note  string `api:"note,min=internal,authz=users.notes:read"`
}

type GetUserIn struct {
	ID string `api:"id,path"`
}

type ListUsersIn struct {
	Limit *int `api:"limit"`
}

type CreateUserIn struct {
	Name  string `api:"name"`
	Email string `api:"email"`
	Note  string `api:"note,min=internal,optional"`
}

type DeleteUserIn struct {
	ID string `api:"id,path"`
}

type Deleted struct{}

type ExportUsersIn struct{}

// Actions は、この API の権限の一覧（開発用のトークンに渡す）。
var Actions = []string{"users:read", "users:list", "users:create", "users:delete", "users.notes:read"}

// Store はインメモリのユーザーの保存先。
type Store struct {
	mu    sync.Mutex
	users []User
	next  int // 採番。削除しても戻さない。
}

// Registry は操作の定義を返す。
func Registry(s *Store) *define.Registry {
	get := define.Query[GetUserIn, User]("users.get",
		define.Doc("ユーザーを取得する"),
		define.Authz("users:read", define.Resource("user", "id")),
		define.Expose(define.Internal, define.REST, define.GRPC),
		define.Expose(define.Partner, define.REST),
		define.Expose(define.Public, define.REST),
		define.RateLimit(define.Partner, "600/min"),
		define.RateLimit(define.Public, "60/min"),
	).Handle(func(_ context.Context, in GetUserIn) (User, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, u := range s.users {
			if u.ID == in.ID {
				return u, nil
			}
		}
		return User{}, define.Errorf(define.CodeNotFound, "user %s", in.ID)
	})

	list := define.Query[ListUsersIn, []User]("users.list",
		define.Doc("ユーザーの一覧"),
		define.Authz("users:list"),
		define.Checks("users:read"),
		define.Expose(define.Internal, define.REST, define.GRPC),
		define.Expose(define.Partner, define.REST),
		define.RateLimit(define.Partner, "120/min"),
	).Handle(func(ctx context.Context, in ListUsersIn) ([]User, error) {
		s.mu.Lock()
		users := slices.Clone(s.users)
		s.mu.Unlock()
		// 見てよいユーザーだけを返す。
		users, err := define.Filter(ctx, "users:read", users, func(u User) port.CheckItem { return define.On("user", u.ID) })
		if err != nil {
			return nil, err
		}
		if in.Limit != nil && *in.Limit < len(users) {
			users = users[:max(*in.Limit, 0)]
		}
		return users, nil
	})

	create := define.Command[CreateUserIn, User]("users.create",
		define.Doc("ユーザーを作る"),
		define.Authz("users:create"),
		define.Expose(define.Internal, define.REST, define.GRPC),
	).Handle(func(_ context.Context, in CreateUserIn) (User, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.next++
		u := User{ID: fmt.Sprintf("usr_%d", s.next), Name: in.Name, Email: in.Email, Note: in.Note}
		s.users = append(s.users, u)
		return u, nil
	})

	del := define.Command[DeleteUserIn, Deleted]("users.delete",
		define.Doc("ユーザーを消す"),
		define.Authz("users:delete", define.Resource("user", "id")),
		define.Expose(define.Internal, define.REST, define.GRPC),
	).Handle(func(_ context.Context, in DeleteUserIn) (Deleted, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, u := range s.users {
			if u.ID == in.ID {
				s.users = append(s.users[:i], s.users[i+1:]...)
				return Deleted{}, nil
			}
		}
		return Deleted{}, define.Errorf(define.CodeNotFound, "user %s", in.ID)
	})

	// 契約に export のある Org だけが使える。1回に出せる件数も契約で決まる（契約に無ければ全部）。
	export := define.Query[ExportUsersIn, []User]("users.export",
		define.Doc("ユーザーをまとめて書き出す"),
		define.Authz("users:list"),
		define.Checks("users:read"),
		define.Feature("export"),
		define.Expose(define.Internal, define.REST),
		define.Expose(define.Partner, define.REST),
	).Handle(func(ctx context.Context, _ ExportUsersIn) ([]User, error) {
		s.mu.Lock()
		users := slices.Clone(s.users)
		s.mu.Unlock()
		// 一覧と同じく、見てよいユーザーだけを書き出す。
		users, err := define.Filter(ctx, "users:read", users, func(u User) port.CheckItem { return define.On("user", u.ID) })
		if err != nil {
			return nil, err
		}
		if limit, ok := define.LimitFrom(ctx, "export_rows"); ok && limit < int64(len(users)) {
			users = users[:max(limit, 0)]
		}
		return users, nil
	})

	return define.NewRegistry(define.WithName("users")).Add(get, list, create, del, export)
}
