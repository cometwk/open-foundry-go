# 自动加载上一级目录的 .env
-include ../.env
export


# 定义测试包路径
# TEST_PACKAGES :=  ./{odl,ir,spi,}/...
TEST_PACKAGES :=  ./spi/...

.PHONY: all test run

all:test

run:
	cd ./cmd && go run . run

# 执行 MySQL 模块测试
test-mysql:
	@echo "==> Running MySQL OBDA tests..."
	@go test $(TEST_PACKAGES) -v 2>&1 | tail -250

test:
	@go test $(TEST_PACKAGES) -v 
