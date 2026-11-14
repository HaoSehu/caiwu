<?php

declare(strict_types=1);

namespace App\Http\Controllers\Open\V1;

use App\Http\Controllers\Controller;
use App\Http\Requests\Open\V1\ListServicesRequest;
use App\Http\Resources\Service\V2\ServiceDetailResource;
use App\Services\ClientServiceConsole\ClientServiceConsoleService;
use Illuminate\Http\Request;

/**
 * 开放 API：实例查询与状态。
 *
 * 薄层：参数校验在 FormRequest，归属收敛与上游读取都在 ClientServiceConsoleService。
 * 鉴权身份由 AuthenticateOpenApi 通过 $request->setUserResolver() 注入，这里照常读 $request->user()。
 */
class ServiceController extends Controller
{
    public function __construct(
        private readonly ClientServiceConsoleService $services,
    ) {}

    public function index(ListServicesRequest $request)
    {
        return $this->success($this->services->paginateForUser($request->user(), $request->filters()));
    }

    public function show(Request $request, int $id)
    {
        $detail = $this->services->sanitizeClientDetail(
            $this->services->getDetailForUser($request->user(), $id, false, true)
        );

        return $this->success([
            'service' => (new ServiceDetailResource($detail))->resolve(),
        ]);
    }

    public function powerStatus(Request $request, int $id)
    {
        return $this->success($this->services->getPowerStatusForUser($request->user(), $id));
    }

    public function reinstallOptions(Request $request, int $id)
    {
        return $this->success(
            $this->services->getReinstallOptionsForUser($request->user(), $id, $this->booleanQuery($request, 'refresh'))
        );
    }
}
